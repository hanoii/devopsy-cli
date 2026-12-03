package main

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/forward"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// --forward: a port of a service's container on the operator's loopback. Three pieces, one
// process each: the operator's devopsy, which listens (runForward); --forward-serve on the
// server, which finds the container and execs the relay's docker run (runForwardServe); and
// the relay, devopsy itself in the container's namespaces (runForwardRelay). The frames go
// from the operator's devopsy straight to the relay over the session's stdio (forward).

// ForwardFlag is devopsy @<target> --forward [<local port>:]<service>:<port>.
const ForwardFlag = "--forward"

// forwardSpec reads --forward's word: the local port (the service's when not given, 0 for any
// free one), the service and its port.
func forwardSpec(word string) (local int, service string, port int, ok bool) {
	parts := strings.Split(word, ":")
	if len(parts) == 2 {
		parts = append([]string{parts[1]}, parts...)
	}
	if len(parts) != 3 || !serviceName.MatchString(parts[1]) {
		return 0, "", 0, false
	}
	p, ok := door.RelayPort(parts[2])
	if !ok {
		return 0, "", 0, false
	}
	if parts[0] == "0" {
		return 0, parts[1], p, true
	}
	l, ok := door.RelayPort(parts[0])
	return l, parts[1], p, ok
}

// serviceName is a compose service's name, as compose takes one.
var serviceName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`)

// runForward implements devopsy @<target> --forward: the local port bound first, so a port
// taken refuses before anything runs on the server; then one session whose stdin and stdout
// are the relay's, connections taken only once its ready frame came. It ends on Ctrl-C (130),
// the session's loss, the service's container stopping (the relay dies with it: 137), or a
// frame that breaks the protocol, the relay's frames being its target's to forge.
func runForward(t *remote.Target, projectName string, args []string) int {
	spec := "[<local port>:]<service>:<port>"
	if len(args) != 1 {
		return usage(t, cli.WordsError(ForwardFlag, args, spec))
	}
	local, service, port, ok := forwardSpec(args[0])
	if !ok {
		return usage(t, cli.UsageError{Flag: ForwardFlag, Word: args[0], Details: []string{"it takes " + spec + ", like traefik:8080 or 9000:traefik:8080"}})
	}
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(local)))
	if err != nil {
		report.Say(report.ErrorLevel, "cannot listen on 127.0.0.1:"+strconv.Itoa(local)+": "+report.Default().Words(err), nil,
			report.Fix("give another local port, or 0 for any free one:", "devopsy @"+targetRef(t)+" "+ForwardFlag+" 0:"+service+":"+strconv.Itoa(port)))
		return 1
	}
	defer ln.Close()
	return forwardOver(t, ln, args[0], service, port, func(ctx context.Context, stdin *os.File, stdout *os.File) int {
		code, err := remote.Call{Target: t, Script: remote.ForwardScript(t, projectName, service, port), Heartbeat: true, NoInterrupt: true, Stdin: stdin, Stdout: stdout}.Run(ctx)
		if err != nil {
			report.SayErr(report.ErrorLevel, err)
			return 1
		}
		return code
	})
}

// forwardOver carries the forward on ln over a session session runs, its stdin and stdout
// the pipes given, until it ends, and says how it ended: its exit. word is --forward's, as
// typed, for the command that forwards again.
func forwardOver(t *remote.Target, ln net.Listener, word, service string, port int, session func(ctx context.Context, stdin, stdout *os.File) int) int {
	toR, toW, err := os.Pipe()
	if err != nil {
		return failErr(err)
	}
	fromR, fromW, err := os.Pipe()
	if err != nil {
		return failErr(err)
	}
	defer toW.Close()
	defer fromR.Close()
	// SIGPIPE left out: a write into the session's stdin failing is the session's end, which
	// its exit says.
	interrupt, stop := interruptibleBy(syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	// The session ends at a Ctrl-C (interrupt) and at a frame that breaks the protocol (cut).
	ctx, cut := context.WithCancel(interrupt)
	defer cut()
	ended := make(chan int, 1)
	go func() {
		code := session(ctx, toR, fromW)
		toR.Close()
		fromW.Close()
		ended <- code
	}()
	to := service + ":" + strconv.Itoa(port)
	var ready atomic.Bool
	op := forward.Operator{Listener: ln, Beat: time.Duration(forwardBeat()) * time.Second,
		OnReady: func() {
			ready.Store(true)
			report.Info("forwarding " + ln.Addr().String() + " to " + to + " on @" + targetRef(t) + ": Ctrl-C ends it")
		},
		OnReset: func(_ uint32, reason byte) {
			report.Warn("a connection to " + to + " was " + forward.ResetSays(reason) + " there")
		},
		OnRefused: func() {
			report.Warn("a connection refused here: " + strconv.Itoa(forward.MaxStreams) + " are open already")
		},
	}
	done := make(chan error, 1)
	go func() { done <- op.Run(fromR, toW) }()
	var runErr error
	select {
	case runErr = <-done:
	case <-interrupt.Done():
		// The relay's stdin closed at once: it ends at its EOF, and the session with it,
		// whatever holds the session's output meanwhile.
		toW.Close()
		runErr = <-done
	}
	// Nothing more to send: the relay ends at its stdin's EOF, and the session with it.
	toW.Close()
	if forward.IsProtocolError(runErr) {
		cut()
		<-ended
		// Before the relay's ready frame, what came back is the session's own (a server's shell
		// that prints at login); after it, the relay's output, which its target can write into.
		hint := report.Hint("something on @" + targetRef(t) + " wrote into the session's output before the relay started (a shell startup file that prints)")
		if ready.Load() {
			hint = report.Hint("a process in " + service + "'s container can write into the relay's output: what runs there decides what this side reads")
		}
		report.Say(report.ErrorLevel, "the forward ended on what came back from @"+targetRef(t)+": "+report.Default().Words(runErr), nil, hint)
		return 1
	}
	code := <-ended
	if code == sshLost && interrupt.Err() == nil {
		// A signal to the whole group (timeout(1), a job cancelled, a terminal closed) reaches
		// the session's ssh too, whose end may be seen before devopsy's own signal: it gets a
		// moment to arrive, so the end is said as the interrupt it is, never a connection lost.
		select {
		case <-interrupt.Done():
		case <-time.After(signalGrace):
		}
	}
	if interrupt.Err() != nil {
		return 130
	}
	switch code {
	case 0:
		report.Error("the forward to " + to + " on @" + targetRef(t) + " ended: its relay heard nothing from here for too long")
		return 1
	case 125:
		// Docker said why on stderr: the container gone between its listing and the run.
		return 1
	case 137:
		report.Say(report.ErrorLevel, "the forward to "+to+" on @"+targetRef(t)+" ended: the service's container stopped or restarted, or the relay was killed", nil,
			report.Fix("forward it again once it runs:", "devopsy @"+targetRef(t)+" "+ForwardFlag+" "+word))
		return 1
	case sshLost:
		report.Say(report.ErrorLevel, lostSays(t, "", "the forward ended"), nil)
		return sshLost
	}
	return code
}

// signalGrace is how long a session's end waits for devopsy's own signal when both came of
// one signal to the group: the delivery of two processes' signals, never a network's time.
const signalGrace = 500 * time.Millisecond

// runForwardServe is the hidden remote.ForwardServeFlag, in the target's current release as
// the session's user: the service's container number 1, as compose exec picks, then the
// relay's docker run in its place (door.Relay), stdio untouched, so the session's are the
// relay's. A project user's docker is the door, which writes the line again from its own
// values. Nothing here writes stdout. A container in a pid namespace not its own (a pid: of
// the host's or another service's) outlives nothing with the relay, so its relay runs under
// watchRelay instead.
func runForwardServe(cwd string, args []string) int {
	if len(args) != 2 || !serviceName.MatchString(args[0]) {
		return usage(nil, cli.WordsError(remote.ForwardServeFlag, args, "<service>", "<port>"))
	}
	service := args[0]
	port, ok := door.RelayPort(args[1])
	if !ok {
		return usage(nil, cli.UsageError{Flag: remote.ForwardServeFlag, Word: args[1], Details: []string{"a port is 1 to 65535"}})
	}
	name := composeName(cwd)
	envUID, _, err := cli.LoadedUIDs(cwd, os.Environ())
	if err != nil {
		return failErr(err)
	}
	uid, err := strconv.ParseUint(envUID, 10, 32)
	if err != nil {
		return failErr(errors.New("this environment's uid: " + envUID))
	}
	if err := ensureUtilImage(context.Background()); err != nil {
		return failErr(err)
	}
	out, err := exec.Command("docker", "ps", "-q", "--no-trunc",
		"--filter", "label=com.docker.compose.project="+name, "--filter", "label=com.docker.compose.service="+service,
		"--filter", "label=com.docker.compose.container-number=1", "--filter", "label=com.docker.compose.oneoff=False").Output()
	if err != nil {
		return failErr(errors.New("listing " + service + "'s containers: " + report.Default().Words(err)))
	}
	ids := strings.Fields(string(out))
	switch {
	case len(ids) == 0:
		return fail(service + " has no running container in " + name + ": nothing to forward to")
	case len(ids) > 1:
		return fail(service + " has " + strconv.Itoa(len(ids)) + " containers numbered 1 in " + name + ": which one is not clear")
	}
	r := forwardRelay(ids[0], uint32(uid), name, port)
	docker, err := exec.LookPath("docker")
	if err != nil {
		return failErr(err)
	}
	run, err := targetRun(ids[0])
	if err != nil {
		return failErr(errors.New("reading " + service + "'s container: " + report.Default().Words(err)))
	}
	if run.pidMode != "" && run.pidMode != "private" {
		return watchRelay(docker, r, run, time.Duration(r.Beat)*time.Second)
	}
	// devopsy replaces itself: a SIGKILL of docker is then the session's 137, never the
	// shell's.
	return failErr(syscall.Exec(docker, append([]string{"docker"}, r.Run()...), os.Environ()))
}

// targetState is a relay's target as docker inspect gives it: whether it runs, since when,
// and its pid mode, "" (or "private") for a namespace of its own.
type targetState struct {
	id, running, startedAt, pidMode string
}

// targetFormat is what targetRun reads, the pid mode last since it may be empty.
const targetFormat = "{{.State.Running}} {{.State.StartedAt}} {{.HostConfig.PidMode}}"

// targetInspect is docker's arguments for targetRun: a project user's door takes them.
func targetInspect(id string) []string { return []string{"inspect", "--format", targetFormat, id} }

// targetRun reads the container id's run (targetFormat).
func targetRun(id string) (targetState, error) {
	out, err := exec.Command("docker", targetInspect(id)...).Output()
	if err != nil {
		return targetState{}, err
	}
	f := strings.Fields(string(out))
	if len(f) < 2 || len(f) > 3 {
		return targetState{}, errors.New("docker inspect said " + strconv.Quote(strings.TrimSpace(string(out))))
	}
	t := targetState{id: id, running: f[0], startedAt: f[1]}
	if len(f) == 3 {
		t.pidMode = f[2]
	}
	return t, nil
}

// watchRelay runs the relay's docker run as a child, stdio its own, and reads its target every
// beat: once the target is gone, stopped or started again, the relay gets SIGTERM (docker
// passes it on) and the session ends with 137, as a relay sharing its target's own pid
// namespace ends. Else the session ends with the relay's exit.
func watchRelay(docker string, r door.Relay, run targetState, beat time.Duration) int {
	cmd := exec.Command(docker, r.Run()...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		return failErr(err)
	}
	done := make(chan struct{})
	var ended atomic.Bool
	go func() {
		t := time.NewTicker(beat)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
			}
			now, err := targetRun(run.id)
			if err != nil || now.running != "true" || now.startedAt != run.startedAt {
				ended.Store(true)
				_ = cmd.Process.Signal(syscall.SIGTERM)
				// A relay that outlives it is cut from its stdin: it ends at that EOF.
				select {
				case <-done:
				case <-time.After(beat):
					_ = cmd.Process.Kill()
				}
				return
			}
		}
	}()
	err := cmd.Wait()
	close(done)
	if ended.Load() {
		return 137
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal())
		}
		return ee.ExitCode()
	}
	if err != nil {
		return failErr(err)
	}
	return 0
}

// forwardBeat is a forward's beat in seconds, the operator's pings and the relay's count
// alike: the session's (remote.HeartbeatEvery), at most door.RelayMaxBeat. The session's
// script carries the operator's to the server, so both ends read the same.
func forwardBeat() int {
	return min(max(int(remote.HeartbeatEvery().Seconds()), 1), door.RelayMaxBeat)
}

// forwardRelay is the relay runForwardServe runs: into target, the full id of the service's
// container in the environment of compose name name, as uid, dialing port.
func forwardRelay(target string, uid uint32, name string, port int) door.Relay {
	return door.Relay{Target: target, UID: uid, Devopsy: devopsyPath(), Env: name,
		Name: newContainer("forward", name, strconv.Itoa(os.Getpid()), door.RelayTask).name, Port: port, Beat: forwardBeat(), Image: remote.UtilImage}
}

// runForwardRelay is the relay (door.RelayFlag), in its container: forward.Relay on stdin and
// stdout to 127.0.0.1:<port>. Its exits stay apart from docker's and the kernel's (125 to 127,
// 137): 0 at the session's end, its quiet time or its stdout gone, 1 for a bad argument or a
// frame that broke the protocol.
func runForwardRelay(args []string) int {
	if len(args) != 2 {
		return fail(door.RelayFlag + " takes <port> <beat>")
	}
	port, beat, ok := door.RelayArgs(args[0], args[1])
	if !ok {
		return fail(door.RelayFlag + ": a port of 1 to 65535 and a beat of 1 to " + strconv.Itoa(door.RelayMaxBeat) + " seconds, not " + args[0] + " " + args[1])
	}
	// A write to a closed stdout is the session's end, said by its error, never a SIGPIPE.
	signal.Ignore(syscall.SIGPIPE)
	err := forward.Relay(os.Stdin, os.Stdout, port, time.Duration(beat)*time.Second, remote.QuietBeats)
	if forward.IsProtocolError(err) {
		return failErr(err)
	}
	return 0
}
