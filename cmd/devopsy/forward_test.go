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
	// A terminal's Ctrl-C reaches the session's ssh too: ssh ignores it (NoInterrupt), so the
	// forward goes on carrying, and the Ctrl-C devopsy takes ends it with 130, never with the
	// session's 255 when ssh would die first.
	kids, _ := exec.Command("pgrep", "-P", strconv.Itoa(r.cmd.Process.Pid)).Output()
	if len(strings.Fields(string(kids))) == 0 {
		t.Fatalf("no session under the forward:\n%s", r.out.String())
	}
	for _, k := range strings.Fields(string(kids)) {
		pid, _ := strconv.Atoi(k)
		_ = syscall.Kill(pid, syscall.SIGINT)
	}
	if _, err := conns[0].Write([]byte("still\n")); err != nil {
		t.Errorf("after a SIGINT to the session's ssh: %v", err)
	}
	_ = conns[0].SetReadDeadline(time.Now().Add(startWait))
	if got, err := bufio.NewReader(conns[0]).ReadString('\n'); got != "still\n" {
		t.Errorf("after a SIGINT to the session's ssh, the forward carries %q, %v\n%s", got, err, r.out.String())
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

// A SIGTERM (timeout(1), a CI job cancelled, a unit stopped) or a SIGHUP (the terminal
// closed) to the whole group ends the session's ssh beside devopsy: the forward ends with 130,
// an interrupt (internals/sessions.md), never with 255 and a connection lost. Many forwards
// at once, so that a race between the two ends would show in any run.
func TestForwardGroupSignals(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	port := echoServer(t)
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP} {
		runs := make([]*forwardRun, 48)
		for i := range runs {
			runs[i] = startForward(s, []string{"FAKE_FORWARD_IDS=ctr1"}, "0:app:"+strconv.Itoa(port))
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
			t.Errorf("%v to the group: %d of %d forwards did not exit 130, the last one %s", sig, other, len(runs), said)
		}
	}
}

// A forward ends with 1, and says why, when the service has no container running, when
// docker refuses the relay (125, its own words), when the relay dies with its target (137) or
// is ended once a target outside a pid namespace of its own restarts,
// when the relay ends on its quiet time (0), and when what comes back is no frame, a process
// of the target's writing into the relay's output.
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
		// A target in the host's pid namespace, which outlives its restart: the relay is ended
		// for it.
		{"the target restarts, sharing the host's pids", []string{"FAKE_FORWARD_IDS=ctr1", "FAKE_FORWARD_PID=host", "FAKE_FORWARD_RESTART=kill"}, true, "the service's container stopped or restarted"},
		// The same target stopped for good, or removed (a recreate, whose container is another):
		// its relay is ended as for a restart. A beat of a second, the wait between two reads.
		{"the target stops, sharing the host's pids", []string{"FAKE_FORWARD_IDS=ctr1", "FAKE_FORWARD_PID=host", "FAKE_FORWARD_STOP=kill", remote.HeartbeatEveryEnv + "=1"}, true, "the service's container stopped or restarted"},
		{"the target is removed, sharing another's pids", []string{"FAKE_FORWARD_IDS=ctr1", "FAKE_FORWARD_PID=container:ctr2", "FAKE_FORWARD_RM=kill", remote.HeartbeatEveryEnv + "=1"}, true, "the service's container stopped or restarted"},
		{"the relay's quiet time", []string{"FAKE_FORWARD_IDS=ctr1", "FAKE_FORWARD_QUIET=1"}, false, "heard nothing from here"},
		// A watched relay's own end is the session's, as an exec'd one's: its quiet time's 0,
		// never the 137 of a target's end.
		{"the relay's quiet time, sharing the host's pids", []string{"FAKE_FORWARD_IDS=ctr1", "FAKE_FORWARD_PID=host", "FAKE_FORWARD_QUIET=1"}, false, "heard nothing from here"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s := newSyncSetup(t)
			s.releaseProd(nil)
			env := c.env
			kill := filepath.Join(t.TempDir(), "kill")
			for i, e := range env {
				if k, ok := strings.CutSuffix(e, "=kill"); ok {
					env[i] = k + "=" + kill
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

// A watched target's read that fails for another reason than the container being gone (its
// daemon a moment out of reach, the door not starting) is no end of the target: the forward
// goes on carrying. Bug: watchRelay takes any failed read for the target gone, so the forward
// ends with 137, said as "the service's container stopped or restarted", while it runs on;
// onlyGone (serverfacts.go) already tells the two apart.
func TestForwardWatchOutlivesAFailedRead(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	flaky := filepath.Join(t.TempDir(), "flaky")
	r := startForward(s, []string{"FAKE_FORWARD_IDS=ctr1", "FAKE_FORWARD_PID=host", "FAKE_FORWARD_FLAKY=" + flaky, remote.HeartbeatEveryEnv + "=1"}, "0:app:"+strconv.Itoa(echoServer(t)))
	local := r.ready()
	ended := make(chan int, 1)
	go func() { ended <- r.wait() }()
	reads := func() int {
		b, _ := os.ReadFile(s.log)
		return strings.Count(string(b), "inspect --format {{.State.Running}}")
	}
	// Polls until ok, failing at once when the forward ends meanwhile.
	until := func(what string, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(startWait); !ok(); time.Sleep(50 * time.Millisecond) {
			select {
			case code := <-ended:
				t.Fatalf("the forward ended (%d) %s:\n%s", code, what, r.out.String())
			default:
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: not within %v", what, startWait)
			}
		}
	}
	write(t, flaky, "", 0o644)
	until("before its watch's read failed", func() bool { return fileExists(flaky + ".failed") })
	if err := os.Remove(flaky); err != nil {
		t.Fatal(err)
	}
	n := reads()
	until("on its watch's failed read", func() bool { return reads() > n })
	c, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(local))
	if err != nil {
		t.Fatalf("after a failed read: %v\n%s", err, r.out.String())
	}
	defer c.Close()
	if _, err := c.Write([]byte("still\n")); err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(startWait))
	if got, err := bufio.NewReader(c).ReadString('\n'); got != "still\n" {
		t.Errorf("after a failed read, the forward carries %q, %v\n%s", got, err, r.out.String())
	}
	_ = r.cmd.Process.Signal(syscall.SIGINT)
	if code := <-ended; code != 130 {
		t.Errorf("a Ctrl-C: %d\n%s", code, r.out.String())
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
