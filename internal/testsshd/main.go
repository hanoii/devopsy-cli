// Command testsshd is the test fakes' sshd, built once by a test binary that needs it, so a
// session's start costs a small binary's, never the test binary's.
//
//	DEVOPSY_TEST_SSHD="<mode>[ <signal>...]" testsshd <command>...
//
// It is the operator's ssh and the server's sshd at once. The server's part runs args
// as sshd runs a session's command: in a session of its own, which it leads, its signals at
// their defaults, over pipes of its own, never the operator's streams. The ssh's part relays
// them and exits with the command's exit, 255 for one killed by a signal; on SIGINT, SIGTERM
// or SIGHUP it exits 255 at once, as OpenSSH's client loop does, unless it started with that
// signal ignored (remote.Call's NoInterrupt), which OpenSSH keeps: ignored names
// them, as the sshd script found them, since Go keeps an inherited SIGTERM's ignore from no
// program. The command is then left to its stdin's EOF and its output's broken pipe, as a
// server's is when its client goes.
//
// With mode "mux", the ssh is a ControlMaster's mux client (ssh -o ControlMaster=auto with a
// master already up, what --ssh-config suggests): OpenSSH's mux_client_request_session
// installs its own handler for SIGHUP, SIGINT and SIGTERM whatever it inherited, and exits 255
// on any of them (mux.c, control_client_sighandler).
//
// Rules: the Checks in AGENTS.md.
package main

import (
	"io"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"
)

// sshdEnv is the mode, then the signals the fake's sshd script came with ignored.
const sshdEnv = "DEVOPSY_TEST_SSHD"

func main() {
	mode, ignored, _ := strings.Cut(os.Getenv(sshdEnv), " ")
	if len(os.Args) < 2 {
		os.Exit(2)
	}
	sshd(mode, ignored, os.Args[1:])
}

func sshd(mode, ignored string, args []string) {
	sigs := map[string]os.Signal{"INT": syscall.SIGINT, "TERM": syscall.SIGTERM, "HUP": syscall.SIGHUP}
	takes := map[os.Signal]bool{}
	for name, sig := range sigs {
		takes[sig] = !slices.Contains(strings.Fields(ignored), name) || mode == "mux"
	}
	// All caught, so the command's are at their defaults: exec resets a caught signal, never
	// an ignored one.
	got := make(chan os.Signal, len(sigs))
	for _, sig := range sigs {
		signal.Notify(got, sig)
	}
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, sshdEnv+"=") })
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	// Pipes of this process's, not the files, which close with it. sshd takes SIGPIPE itself: a
	// client gone fails a copy to it and never kills sshd, which closes its end of the
	// command's pipe, so the command's next write there breaks, and its exit is still this one's.
	// Caught, never ignored, as OpenSSH's child sets it back to its default: an ignore would
	// pass to the command, whose write would then fail where a server's dies of the signal.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
	// Pipes made here, not by exec's StdoutPipe, which needs every read done before its Wait:
	// sshd reaps the command as it exits, while what the command started may hold its output
	// long after (a fake that kills it outright and waits until it is gone, killParent, which
	// a zombie never is).
	stdout, outW := pipe()
	stderr, errW := pipe()
	inR, in := pipe()
	cmd.Stdin, cmd.Stdout, cmd.Stderr = inR, outW, errW
	if err := cmd.Start(); err != nil {
		panic(err)
	}
	for _, f := range []*os.File{inR, outW, errW} {
		_ = f.Close()
	}
	reaped := make(chan struct{})
	go func() { _ = cmd.Wait(); close(reaped) }()
	var copies sync.WaitGroup
	for _, c := range []struct {
		dst io.Writer
		src io.ReadCloser
	}{{os.Stdout, stdout}, {os.Stderr, stderr}} {
		copies.Add(1)
		go func() {
			defer copies.Done()
			if _, err := io.Copy(c.dst, c.src); err != nil {
				_ = c.src.Close()
			}
		}()
	}
	// Never waited for: ssh ends with its command, whatever its stdin still holds.
	go func() { _, _ = io.Copy(in, os.Stdin); _ = in.Close() }()
	go func() {
		for sig := range got {
			if takes[sig] {
				os.Exit(255)
			}
		}
	}()
	copies.Wait()
	<-reaped
	// Its stdin closed once its output ended, not at its exit alone.
	_ = in.Close()
	if st, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && st.Signaled() {
		os.Exit(255)
	}
	os.Exit(cmd.ProcessState.ExitCode())
}

// pipe is a pipe between this process and the command: its read end and its write end.
func pipe() (r, w *os.File) {
	r, w, err := os.Pipe()
	if err != nil {
		panic(err)
	}
	return r, w
}
