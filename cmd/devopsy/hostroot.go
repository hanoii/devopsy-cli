package main

import (
	"cmp"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"

	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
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
	// Mounts adds CAP_SYS_ADMIN, for a mount namespace of the run's own (unshare -m): the
	// door's pieces' check of devopsy's drop-in with sshd, on a copy of sshd's config the host
	// never sees. Docker's AppArmor profile refuses mounts, so it goes with Unconfined.
	Mounts bool
	// Unconfined runs without Docker's AppArmor profile, which a host whose dbus-daemon applies
	// AppArmor's rules refuses the system bus (the reboot's call to logind), and which lets a
	// container ptrace, so see under /proc's hidepid, only its own peers (the door's pieces'
	// look at sshd).
	Unconfined bool
	// Script runs as /bin/sh -c, its arguments after "sh" as $0.
	Script string
	Args   []string
	// Stderr is where the run's stderr goes, errOut when nil: the lines its script proved with
	// the run's token as the writer's own when it proves (report.Prover), as text when not.
	Stderr io.Writer
	// Docker is the docker client run, "docker" when empty: the door names the real one.
	Docker string
	// Here: run only through a Docker that is this host's (dockerHere), asked once the image
	// is there (runIfReady): a release's and the door's read, which the setup's refusals do
	// not guard.
	Here bool
}

// dockerArgs is docker's command line for r: its stdin kept open (-i) for the run's token, which
// its script reads first (remote.ProofRead).
func (r hostRun) dockerArgs() []string {
	a := []string{"run", "--rm", "--network", "none", "-i"}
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
	if r.Mounts {
		a = append(a, "--cap-add", "SYS_ADMIN")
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
	a = append(a, "-v", bind, "--pull", "never", remote.UtilImage, "chroot", "/host", "/bin/sh", "-c", remote.ProofRead()+r.Script)
	if len(r.Args) > 0 {
		a = append(append(a, "sh"), r.Args...)
	}
	return a
}

// run readies the util image, then runs r, its stdout into stdout and its stderr devopsy's:
// an error readying the image comes as it is, and a failed run as failed words it.
func (r hostRun) run(stdout io.Writer, failed func(error) error) error {
	if err := ensureUtilImageWith(context.Background(), cmp.Or(r.Docker, "docker"), os.Environ()); err != nil {
		return err
	}
	return r.runReady(context.Background(), stdout, failed)
}

// runSaid runs r (run), its stdout and stderr one writer (runLines): each line into out, said
// with say as it comes unless quiet drops it, every line held with no say. The writer is
// returned flushed, with what it held.
func (r hostRun) runSaid(out io.Writer, say func(string) bool, quiet func() bool, failed func(error) error) (*lineWriter, error) {
	w := runLines(out, say, quiet)
	r.Stderr = w
	err := r.run(w, failed)
	w.Flush()
	return w, err
}

// read runs r as a read of the host as root, through a Docker that is this host's alone
// (Here): with build, the util image readied first, said as building when it is made (a setup's
// facts, a read it cannot go without); without, only where it is there already (runIfReady).
func (r hostRun) read(ctx context.Context, build bool, building string, stdout io.Writer, failed func(error) error) error {
	r.Here = true
	if build {
		if !dockerHere(dockerInfoWith(ctx, cmp.Or(r.Docker, "docker"))) {
			return errNotThisHost
		}
		if err := ensureUtilImageSaying(ctx, building, cmp.Or(r.Docker, "docker"), os.Environ()); err != nil {
			return err
		}
		return r.runReady(ctx, stdout, failed)
	}
	return r.runIfReady(ctx, stdout, failed)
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

// runReady runs r, the util image there, with a token of its own, never the session's: on the
// run's stdin, its stderr read apart by it (report.ProofReader), so a line its script says is
// devopsy's and a tool's that starts the same stays plain.
func (r hostRun) runReady(ctx context.Context, stdout io.Writer, failed func(error) error) error {
	token, err := report.NewToken()
	if err != nil {
		return failed(err)
	}
	stderr := report.NewProofReader(r.stderrSink()).Token(token)
	c := exec.CommandContext(ctx, cmp.Or(r.Docker, "docker"), r.dockerArgs()...)
	c.Stdin, c.Stdout, c.Stderr = strings.NewReader(token+"\n"), stdout, stderr
	// A run's lines told for both its streams (runLines) come through the reader alone, one pipe,
	// in the order the run printed them.
	if lw, ok := r.Stderr.(*lineWriter); ok && stdout == io.Writer(lw) {
		c.Stdout = stderr
	}
	err = c.Run()
	stderr.Flush()
	if err != nil {
		return failed(err)
	}
	return nil
}

// stderrSink is where r's stderr goes, read apart (runReady): a sink takes the run's proven lines
// as it takes them (a root run's lines, runLines), a writer that proves (errOut) says them as its
// own, any other gets them as text.
func (r hostRun) stderrSink() report.Sink {
	w := cmp.Or[io.Writer](r.Stderr, errOut)
	switch s := w.(type) {
	case report.Sink:
		return s
	case report.Prover:
		return report.PassingOn(s)
	}
	return report.AsSink(w)
}

// firewallRun runs script as root on the host with its network, its processes and its
// cgroups (writing the host's files when write): the project users' firewall finds Docker's
// daemon and names its cgroup as the host has them, dockerd's process seen where a host
// hides other users' and ss naming each listener's process (Ptrace, and Unconfined, which
// Docker's AppArmor profile otherwise denies the ptrace read).
func firewallRun(script string, write bool) hostRun {
	return hostRun{Write: write, Network: true, PID: true, Cgroup: true, NetAdmin: true, Ptrace: true, Unconfined: true, Script: script}
}

// addUserRun is --project-users add's host step (remote.DoorHostScript), with no network: id
// is what a user made there takes (takeProjectID), "" when it is there.
func addUserRun(deploy, who, tree, root, id string) hostRun {
	return hostRun{Write: true, Script: remote.DoorHostScript(deploy), Args: []string{who, tree, root, id}}
}

// doorPiecesRun is --project-users setup's root run for the door's pieces
// (remote.DoorPiecesScript), with no network, in the host's pid namespace, on the host whose
// root is hostRoot ("" on the host itself).
func doorPiecesRun(deploy, devopsy, hostRoot string) hostRun {
	return hostRun{Write: true, PID: true, Ptrace: true, Mounts: true, Unconfined: true, Script: remote.DoorPiecesScript(deploy, devopsy), Args: []string{hostRoot}}
}

// doorSetupRun is --project-users setup's root run (remote.ProjectUsersSetupScript), with no
// network and no added capability, in the host's pid namespace for systemctl: systemd refuses
// a peer it cannot see, and every mount goes through it.
func doorSetupRun(args ...string) hostRun {
	return hostRun{Write: true, PID: true, Script: remote.ProjectUsersSetupScript, Args: args}
}
