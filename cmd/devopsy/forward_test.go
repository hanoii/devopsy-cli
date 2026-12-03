package main

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// lockedBuffer is a buffer a process writes while a test reads it.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// echoServer listens on 127.0.0.1 and writes back what each connection sends: the service's
// port, which the fake docker's relay dials on this machine.
func echoServer(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

// forwardRun is devopsy @prod --forward running on a sync setup, its output collected.
type forwardRun struct {
	t   *testing.T
	cmd *exec.Cmd
	out *lockedBuffer
}

func startForward(s *syncSetup, extra []string, word string) *forwardRun {
	s.t.Helper()
	cmd := exec.Command(binary, "@prod", ForwardFlag, word)
	cmd.Dir = s.project
	cmd.Env = append(append([]string{}, s.env...), extra...)
	out := &lockedBuffer{}
	cmd.Stdout, cmd.Stderr = out, out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		s.t.Fatal(err)
	}
	r := &forwardRun{t: s.t, cmd: cmd, out: out}
	s.t.Cleanup(func() {
		if r.cmd.ProcessState == nil {
			_ = r.cmd.Process.Kill()
			_ = r.cmd.Wait()
		}
	})
	return r
}

var forwardingLine = regexp.MustCompile(`forwarding 127\.0\.0\.1:(\d+) to `)

// ready waits for the listening line and returns the local port it names.
func (r *forwardRun) ready() int {
	r.t.Helper()
	for deadline := time.Now().Add(startWait); ; time.Sleep(10 * time.Millisecond) {
		if m := forwardingLine.FindStringSubmatch(r.out.String()); m != nil {
			p, _ := strconv.Atoi(m[1])
			return p
		}
		if r.cmd.ProcessState != nil || time.Now().After(deadline) {
			r.t.Fatalf("no forward:\n%s", r.out.String())
		}
	}
}

// wait waits for devopsy's end, bounded, and returns its exit.
func (r *forwardRun) wait() int {
	r.t.Helper()
	timer := time.AfterFunc(30*time.Second, func() { _ = r.cmd.Process.Kill() })
	defer timer.Stop()
	_ = r.cmd.Wait()
	return r.cmd.ProcessState.ExitCode()
}

// A forward carries connections, several at once, to the service's port inside its first
// container, through the relay docker runs into that container's namespaces as the
// environment's uid; a Ctrl-C ends it with 130.
func TestForwardCarries(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	port := echoServer(t)
	r := startForward(s, []string{"FAKE_FORWARD_IDS=ctr1"}, "0:app:"+strconv.Itoa(port))
	local := r.ready()
	conns := make([]net.Conn, 2)
	for i := range conns {
		c, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(local))
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		conns[i] = c
	}
	for i, c := range conns {
		line := "hello " + strconv.Itoa(i) + "\n"
		if _, err := c.Write([]byte(line)); err != nil {
			t.Fatal(err)
		}
		_ = c.SetReadDeadline(time.Now().Add(startWait))
		if got, err := bufio.NewReader(c).ReadString('\n'); got != line {
			t.Errorf("connection %d: %q, %v\n%s", i, got, err, r.out.String())
		}
	}
	docker, _ := s.logs()
	uid := strconv.FormatUint(uint64(uidsOf("prod").Env), 10)
	if !strings.Contains(docker, "run --rm -i --pull never --network container:ctr1 --pid container:ctr1 ") || !strings.Contains(docker, " --user "+uid+":"+uid+" ") ||
		!strings.Contains(docker, "/devopsy --forward-relay "+strconv.Itoa(port)+" ") {
		t.Errorf("the relay's run:\n%s", docker)
	}
	_ = r.cmd.Process.Signal(syscall.SIGINT)
	if code := r.wait(); code != 130 {
		t.Errorf("a Ctrl-C: %d\n%s", code, r.out.String())
	}
}

// A forward started with SIGHUP ignored (nohup devopsy @prod --forward ... &, left running
// when its terminal closes) keeps carrying when that hangup comes: ssh keeps an inherited
// SIG_IGN for HUP, and so does devopsy (interruptibleBy leaves an ignored hangup alone).
func TestForwardKeepsAnIgnoredHangup(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	cmd := exec.Command("sh", "-c", `trap '' HUP; exec "$0" "$@"`, binary, "@prod", ForwardFlag, "0:app:"+strconv.Itoa(echoServer(t)))
	cmd.Dir = s.project
	cmd.Env = append(append([]string{}, s.env...), "FAKE_FORWARD_IDS=ctr1")
	out := &lockedBuffer{}
	cmd.Stdout, cmd.Stderr = out, out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	r := &forwardRun{t: t, cmd: cmd, out: out}
	t.Cleanup(func() {
		if r.cmd.ProcessState == nil {
			_ = r.cmd.Process.Kill()
			_ = r.cmd.Wait()
		}
	})
	c, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(r.ready()))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	rd := bufio.NewReader(c)
	_ = syscall.Kill(cmd.Process.Pid, syscall.SIGHUP)
	for i := range 20 {
		line := "after the hangup " + strconv.Itoa(i) + "\n"
		_ = c.SetDeadline(time.Now().Add(startWait))
		if _, err := c.Write([]byte(line)); err != nil {
			t.Fatalf("after an ignored SIGHUP: %v\n%s", err, out.String())
		}
		if got, err := rd.ReadString('\n'); got != line {
			t.Fatalf("after an ignored SIGHUP, the forward carries %q, %v\n%s", got, err, out.String())
		}
	}
	_ = cmd.Process.Signal(syscall.SIGINT)
	if code := r.wait(); code != 130 {
		t.Errorf("a Ctrl-C: %d\n%s", code, out.String())
	}
}

// A SIGINT (a terminal's Ctrl-C), a SIGTERM (timeout(1), a CI job cancelled, a unit stopped)
// or a SIGHUP (the terminal closed) to the whole group reaches the session's ssh beside
// devopsy, the server's side apart (FAKE_SSH_APART): the forward ends with 130, an interrupt,
// never with 255 and a connection lost. Many forwards at once, so that a race between the
// two ends would show in any run.
//
// The same through a ControlMaster's mux client (FAKE_SSH_MUX, the connection sharing
// --ssh-config suggests), which takes the three signals whatever it inherited and exits 255
// on them. Bug (review round 1 of fix/session-signals): NoInterrupt's trap is all that keeps
// the session's 255 from racing devopsy's own signal, and a mux client (or a Go program as
// DEVOPSY_SSH_COMMAND, for SIGTERM) undoes it; with the forward's wait for its signal gone,
// some forwards exit 255, "connection lost", where main's forward.go exits 130 (shows on
// Linux, as CI runs it, in every run; macOS's scheduling hides it).
func TestForwardGroupSignals(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	port := echoServer(t)
	for _, c := range []struct {
		fake string
		sig  syscall.Signal
	}{
		{"FAKE_SSH_APART=1", syscall.SIGINT}, {"FAKE_SSH_APART=1", syscall.SIGTERM}, {"FAKE_SSH_APART=1", syscall.SIGHUP},
		{"FAKE_SSH_MUX=1", syscall.SIGINT}, {"FAKE_SSH_MUX=1", syscall.SIGTERM}, {"FAKE_SSH_MUX=1", syscall.SIGHUP},
	} {
		sig := c.sig
		runs := make([]*forwardRun, 48)
		for i := range runs {
			runs[i] = startForward(s, []string{"FAKE_FORWARD_IDS=ctr1", c.fake}, "0:app:"+strconv.Itoa(port))
		}
		for _, r := range runs {
			r.ready()
		}
		// Each run leads its own group (startForward's Setsid), its session's ssh in it.
		codes := make([]int, len(runs))
		var wg sync.WaitGroup
		for i, r := range runs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_ = syscall.Kill(-r.cmd.Process.Pid, sig)
				codes[i] = r.wait()
			}()
		}
		wg.Wait()
		other, said := 0, ""
		for i, code := range codes {
			if code != 130 {
				other++
				said = strconv.Itoa(code) + "\n" + runs[i].out.String()
			}
		}
		if other != 0 {
			t.Errorf("%s, %v to the group: %d of %d forwards did not exit 130, the last one %s", c.fake, sig, other, len(runs), said)
		}
	}
}

// A forward ends with 1, and says why, when the service has no container running, when
// docker refuses the relay (125, its own words), when the relay dies with its target (137),
// a target outside a pid namespace of its own included, when the relay ends on its quiet time
// (0), and when what comes back is no frame, a process of the target's writing into the
// relay's output.
func TestForwardEnds(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		env   []string
		ready bool
		says  string
	}{
		{"no container", nil, false, "app has no running container"},
		{"docker refuses", []string{"FAKE_FORWARD_IDS=ctr1", "FAKE_FORWARD_GONE=1"}, false, "cannot join network namespace"},
		{"a forged frame", []string{"FAKE_FORWARD_IDS=ctr1", "FAKE_FORWARD_FORGE=1"}, false, "forward protocol"},
		{"the target stops", []string{"FAKE_FORWARD_IDS=ctr1", "FAKE_FORWARD_KILL=kill"}, true, "the service's container stopped or restarted"},
		// A target in the host's or another service's pid namespace, whose end does not take
		// the relay down: the relay watches its process (Linux, /proc), here a sleep the test
		// starts and ends, reaped at once (its process gone, as containerd's shim reaps a
		// container's init) or left a zombie.
		{"the target stops, sharing the host's pids", []string{"FAKE_FORWARD_IDS=ctr1", "FAKE_FORWARD_PID=host", "FAKE_FORWARD_TARGET=reaped", remote.HeartbeatEveryEnv + "=1"}, true, "the service's container stopped or restarted"},
		{"the target stops, sharing another's pids", []string{"FAKE_FORWARD_IDS=ctr1", "FAKE_FORWARD_PID=container:ctr2", "FAKE_FORWARD_TARGET=sleep", remote.HeartbeatEveryEnv + "=1"}, true, "the service's container stopped or restarted"},
		{"the relay's quiet time", []string{"FAKE_FORWARD_IDS=ctr1", "FAKE_FORWARD_QUIET=1"}, false, "heard nothing from here"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s := newSyncSetup(t)
			s.releaseProd(nil)
			env := c.env
			kill := filepath.Join(t.TempDir(), "kill")
			var target *exec.Cmd
			reap := false
			for i, e := range env {
				if e == "FAKE_FORWARD_KILL=kill" {
					env[i] = "FAKE_FORWARD_KILL=" + kill
				}
				if e == "FAKE_FORWARD_TARGET=sleep" || e == "FAKE_FORWARD_TARGET=reaped" {
					reap = e == "FAKE_FORWARD_TARGET=reaped"
					if runtime.GOOS != "linux" {
						t.Skip("a relay watches its target in /proc")
					}
					target = exec.Command("sleep", "3600")
					if err := target.Start(); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = target.Process.Kill(); _ = target.Wait() })
					env[i] = "FAKE_FORWARD_TARGET=" + strconv.Itoa(target.Process.Pid)
				}
			}
			r := startForward(s, env, "0:app:"+strconv.Itoa(echoServer(t)))
			if c.ready {
				// A connection sending as the session ends: the write into the session's stdin
				// that fails then (EPIPE, and SIGPIPE on Linux) is the session's end, said by
				// its exit, never taken for a Ctrl-C.
				conn, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(r.ready()))
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				go func() { _, _ = io.Copy(io.Discard, conn) }()
				sent := make(chan struct{})
				go func() {
					buf := make([]byte, 32<<10)
					for first := true; ; first = false {
						if _, err := conn.Write(buf); err != nil {
							return
						}
						if first {
							close(sent)
						}
					}
				}()
				select {
				case <-sent:
				case <-time.After(startWait):
					t.Fatal("the connection sent nothing")
				}
				if err := os.WriteFile(kill, nil, 0o644); err != nil {
					t.Fatal(err)
				}
				if target != nil {
					_ = target.Process.Kill()
					if reap {
						_ = target.Wait()
					}
				}
			}
			if code := r.wait(); code != 1 || !strings.Contains(r.out.String(), c.says) {
				t.Errorf("exit %d:\n%s", code, r.out.String())
			}
			// The fix of a forward its target ended is the command as typed, its local port
			// included.
			if c.ready && !strings.Contains(r.out.String(), ForwardFlag+" 0:app:") {
				t.Errorf("the fix is not the command as typed:\n%s", r.out.String())
			}
		})
	}
}

// A local port already taken refuses before any session.
func TestForwardPortTaken(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	taken := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
	if out, code := s.run(nil, "@prod", ForwardFlag, taken+":app:80"); code != 1 {
		t.Errorf("exit %d:\n%s", code, out)
	}
	if _, ssh := s.logs(); ssh != "" {
		t.Errorf("a session ran:\n%s", ssh)
	}
}

// --forward's word: the local port defaults to the service's.
func TestForwardSpec(t *testing.T) {
	t.Parallel()
	for word, want := range map[string]string{
		"traefik:8080":      "8080 traefik 8080",
		"9000:traefik:8080": "9000 traefik 8080",
		"0:web:80":          "0 web 80",
		"web":               "",
		"web:0":             "",
		"web:65536":         "",
		"-1:web:80":         "",
		"1:2:web:80":        "",
		":80":               "",
		"we b:80":           "",
		"-web:80":           "",
	} {
		l, svc, p, ok := forwardSpec(word)
		got := ""
		if ok {
			got = strconv.Itoa(l) + " " + svc + " " + strconv.Itoa(p)
		}
		if got != want {
			t.Errorf("%q: %q, want %q", word, got, want)
		}
	}
}

// The relay's bound on its beat is the session's default beat (door.RelayMaxBeat), so a
// forward with the default beats as every session does.
func TestForwardBeatBound(t *testing.T) {
	t.Parallel()
	if got := time.Duration(door.RelayMaxBeat) * time.Second; got != remote.HeartbeatEvery() {
		t.Errorf("door.RelayMaxBeat is %v, the default beat %v", got, remote.HeartbeatEvery())
	}
}

// A target's pid mode is shared only when Docker names one, the host's or another container's:
// its own, as Docker says it ("" after the pid), gets no watch, so its relay's line stays the
// one the door takes. A target not running (pid 0) gets none either, its relay's run refused in
// Docker's words; an answer that is no pid and mode is refused.
func TestSharedPid(t *testing.T) {
	t.Parallel()
	for out, want := range map[string]struct {
		pid        int
		shared, ok bool
	}{
		"407 host\n":             {407, true, true},
		"542 container:3dae15\n": {542, true, true},
		"482 \n":                 {482, false, true},
		"482 private\n":          {482, false, true},
		"0 host\n":               {0, false, true},
		"0 \n":                   {0, false, true},
		"\n":                     {},
		"x host\n":               {},
		"407 host x\n":           {},
	} {
		if pid, shared, ok := sharedPid(out); pid != want.pid || shared != want.shared || ok != want.ok {
			t.Errorf("%q: %d %v %v, want %+v", out, pid, shared, ok, want)
		}
	}
}

// A relay ends itself, by a SIGKILL as the kernel's, when the pid it watches is another
// process than its target, one started at another time: a pid given again after the target's
// end is no target still running.
func TestForwardRelayEndsOnAnotherStart(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("a relay watches its target in /proc")
	}
	// This test's own process, which runs on: only its start differs.
	st, ok := procStat(strconv.Itoa(os.Getpid()))
	if !ok {
		t.Fatal("no stat of this process")
	}
	cmd := exec.Command(binary, door.RelayFlag, "8000", "1", strconv.Itoa(os.Getpid()), st.start+"0")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	timer := time.AfterFunc(30*time.Second, func() { _ = stdin.Close() })
	defer timer.Stop()
	err = cmd.Wait()
	ws, _ := cmd.ProcessState.Sys().(syscall.WaitStatus)
	if !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
		t.Errorf("the relay ended with %v, not its own SIGKILL", err)
	}
}

// A Ctrl-C ends a forward with 130 and no error said, through an ssh that keeps NoInterrupt's
// ignored SIGTERM, as OpenSSH does, the relay apart (FAKE_SSH_APART): the relay ends at its
// stdin's EOF, exit 0, and the session with it.
//
// Bug (review round 1 of fix/session-signals): exec.Cmd's Wait gives its context's error for
// a command that exits 0 once its Cancel was sent, and remote.Call.Run returns it as the
// session's own failure. The cancel's SIGTERM ended ssh before (255, no error); ignored now, a
// session that ends in order at its stdin's EOF exits 0 past its cancel, and runForward says
// "error: context canceled" at every Ctrl-C. An import whose second Ctrl-C lands as it ends,
// and a push that completes as it is cancelled, read the same error (failErr, log.Fail).
func TestForwardInterruptSaysNoError(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	r := startForward(s, []string{"FAKE_FORWARD_IDS=ctr1", "FAKE_SSH_APART=1"}, "0:app:"+strconv.Itoa(echoServer(t)))
	r.ready()
	_ = r.cmd.Process.Signal(syscall.SIGINT)
	if code := r.wait(); code != 130 || strings.Contains(r.out.String(), "devopsy: error: ") {
		t.Errorf("a Ctrl-C through an ssh that ignores its cancel's SIGTERM: exit %d, and an error said:\n%s", code, r.out.String())
	}
}
