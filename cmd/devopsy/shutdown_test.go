package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/pathlock"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/shutdown"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// fakeShutdownDocker is Docker as the step sees it: containers by id, each docker command
// recorded as it begins and ends, a project's command held while hold names it, and a start
// that leaves a project's containers starting until polls more reads of the running ones.
type fakeShutdownDocker struct {
	mu      sync.Mutex
	cs      []*shutdown.Container
	events  []string
	notHere bool
	hold    map[string]chan struct{}
	// starting is the health a start gives, and polls how many reads of the running ones
	// it takes to become healthy.
	starting string
	polls    int
	reads    int
	// during, when set, runs as each command begins, given the command.
	during func(what string)
}

func (f *fakeShutdownDocker) info(context.Context) remote.DockerFacts {
	if f.notHere {
		return remote.DockerFacts{Error: "docker info: Cannot connect to the Docker daemon"}
	}
	host, _ := os.Hostname()
	return remote.DockerFacts{Name: host}
}

func (f *fakeShutdownDocker) containers(_ context.Context, ids []string) ([]shutdown.Container, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if ids == nil {
		f.reads++
	}
	var out []shutdown.Container
	for _, c := range f.cs {
		if c.Health == "starting" && f.reads > f.polls {
			c.Health = "healthy"
		}
		if (ids == nil && c.Running) || slices.Contains(ids, c.ID) {
			out = append(out, *c)
		}
	}
	return out, nil
}

func (f *fakeShutdownDocker) run(ctx context.Context, args ...string) error {
	what := strings.Join(args, " ")
	f.mu.Lock()
	f.events = append(f.events, "begin "+what)
	hold, during := f.hold[what], f.during
	f.mu.Unlock()
	if during != nil {
		during(what)
	}
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			f.mu.Lock()
			f.events = append(f.events, "cut "+what)
			f.mu.Unlock()
			return ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.cs {
		switch {
		case len(args) > 3 && args[0] == "compose" && c.Project() == args[2] && !c.Loose():
			if args[3] == "stop" {
				c.Running = false
			} else if services := args[4:]; slices.Contains(services, c.Labels["com.docker.compose.service"]) && services[0] == "--" {
				c.Running, c.Health = true, f.starting
			}
		case args[0] == "stop" && slices.Contains(args[1:], c.ID):
			c.Running = false
		case args[0] == "start" && slices.Contains(args[1:], c.ID):
			c.Running = true
		}
	}
	f.events = append(f.events, "end "+what)
	return nil
}

// at is the index of event in f's events, -1 when it is not there.
func (f *fakeShutdownDocker) at(event string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Index(f.events, event)
}

// sc is a running container of project's service with its restart policy and labels as k=v.
func sc(id, project, service, restart string, labels ...string) *shutdown.Container {
	l := map[string]string{}
	if project != "" {
		l["com.docker.compose.project"], l["com.docker.compose.service"] = project, service
	}
	for _, kv := range labels {
		k, v, _ := strings.Cut(kv, "=")
		l[k] = v
	}
	return &shutdown.Container{ID: id, Restart: restart, Running: true, Labels: l}
}

// shutdownSetup is a step on f, its boot unit enabled, with what it said and the lines it wrote.
func shutdownSetup(t *testing.T, f *fakeShutdownDocker) (*shutdownStep, *lockedBuffer, *[]activity.Line) {
	t.Helper()
	dir := t.TempDir()
	link := filepath.Join(dir, "boot.service")
	if err := testfile.Write(link, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	// A writer the step's goroutines, one a project, may write at once.
	var out lockedBuffer
	var mu sync.Mutex
	var lines []activity.Line
	hundred := 100
	return &shutdownStep{
		docker: f, record: filepath.Join(dir, "shutdown-stopped"), bootLink: link,
		given: func(u string) *int {
			if u == "devopsy-shop" {
				return &hundred
			}
			return nil
		},
		log: report.New(&out, false, 0),
		line: func(l activity.Line) {
			mu.Lock()
			defer mu.Unlock()
			lines = append(lines, l)
		},
		bound: time.Minute, wait: time.Minute, every: 10 * time.Millisecond,
	}, &out, &lines
}

// The server's projects as the stop finds them: a tunnel at 200, a proxy at 100, a project
// user's given 100, two apps at 0, a project user's given none, a shared database at -10, a
// one-off and a container of no project.
func shutdownServer() *fakeShutdownDocker {
	return &fakeShutdownDocker{cs: []*shutdown.Container{
		sc("cf", "cloudflared-prod", "cloudflared", "unless-stopped", shutdown.PriorityLabel+"=200"),
		sc("7f", "traefik-prod", "traefik", "unless-stopped", shutdown.PriorityLabel+"=100"),
		sc("5b", "shop-prod", "web", "unless-stopped", "devopsy.door=devopsy-shop", shutdown.PriorityLabel+"=100"),
		sc("a1", "app-prod", "app", "unless-stopped"),
		sc("ad", "app-prod", "database", "always"),
		sc("a0", "app-prod", "cron", "no"),
		sc("e1", "whoami-prod", "whoami", "unless-stopped"),
		sc("b1", "blog-prod", "web", "unless-stopped", "devopsy.door=devopsy-blog"),
		sc("db", "shared-prod", "db", "unless-stopped", shutdown.PriorityLabel+"=-10"),
		sc("e0", "app-prod", "app", "no", "com.docker.compose.oneoff=True"),
		sc("1c", "", "", "on-failure"),
	}}
}

// A stop goes from the highest priority down, a group's projects together, each group done
// before the next begins, a project user given none not waited for (the shared database's stop
// begins while the blog's still runs), then the loose containers; before its first stop it
// records every running container whose policy brings it back, and its line names what it
// stopped.
func TestShutdownStopsByPriority(t *testing.T) {
	t.Parallel()
	f := shutdownServer()
	release := make(chan struct{})
	f.hold = map[string]chan struct{}{"compose -p blog-prod stop": release}
	s, _, lines := shutdownSetup(t, f)
	done := make(chan struct{})
	go func() { s.stop(context.Background()); close(done) }()
	deadline := time.Now().Add(startWait)
	for f.at("end compose -p shared-prod stop") < 0 {
		if time.Now().After(deadline) {
			t.Fatalf("the shared database's stop waited for the blog's: %v", f.events)
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(release)
	<-done
	before := func(a, b string) {
		t.Helper()
		if ia, ib := f.at(a), f.at(b); ia < 0 || ib < 0 || ia > ib {
			t.Errorf("%q not before %q: %v", a, b, f.events)
		}
	}
	before("end compose -p cloudflared-prod stop", "begin compose -p traefik-prod stop")
	before("end compose -p cloudflared-prod stop", "begin compose -p shop-prod stop")
	before("end compose -p traefik-prod stop", "begin compose -p app-prod stop")
	before("end compose -p shop-prod stop", "begin compose -p whoami-prod stop")
	before("end compose -p app-prod stop", "begin compose -p shared-prod stop")
	before("end compose -p whoami-prod stop", "begin compose -p shared-prod stop")
	before("end compose -p shared-prod stop", "begin stop 1c e0")
	data, err := os.ReadFile(s.record)
	if got := shutdown.ParseRecord(data); err != nil || !slices.Equal(got, []string{"cf", "7f", "5b", "a1", "ad", "e1", "b1", "db", "1c"}) {
		t.Errorf("the record: %v (%v), want every running container but those whose policy is no", got, err)
	}
	if len(*lines) != 1 || (*lines)[0].Kind != activity.KindShutdown || (*lines)[0].Result != activity.ResultOK || len((*lines)[0].Changed) != 9 {
		t.Errorf("the line: %+v", *lines)
	}
}

// A stop changes nothing, its line refused, where no start would follow it (the boot unit's
// link gone) or Docker does not answer here; one whose record does not write stops nothing.
func TestShutdownStopRefuses(t *testing.T) {
	t.Parallel()
	for name, set := range map[string]func(*testing.T, *shutdownStep, *fakeShutdownDocker){
		"the boot unit not enabled": func(_ *testing.T, s *shutdownStep, _ *fakeShutdownDocker) { _ = os.Remove(s.bootLink) },
		"Docker not answering":      func(_ *testing.T, _ *shutdownStep, f *fakeShutdownDocker) { f.notHere = true },
		"the record not written": func(t *testing.T, s *shutdownStep, _ *fakeShutdownDocker) {
			if err := testfile.Write(s.record, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			s.record = filepath.Join(s.record, "x")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := shutdownServer()
			s, out, lines := shutdownSetup(t, f)
			set(t, s, f)
			s.stop(context.Background())
			if len(f.events) != 0 || len(*lines) != 1 || (*lines)[0].Result != activity.ResultRefused || !strings.Contains(out.String(), "nothing stopped") {
				t.Errorf("calls %v, lines %+v, said %q: want nothing stopped, said, and a refused line", f.events, *lines, out.String())
			}
		})
	}
}

// A stop past its bound leaves what it had not stopped to the system and says so on its line,
// failed; a container a start cut by this shutdown left in the record stays in it.
func TestShutdownStopBoundAndEarlierRecord(t *testing.T) {
	t.Parallel()
	f := shutdownServer()
	f.cs = append(f.cs, &shutdown.Container{ID: "0d", Restart: "unless-stopped", Labels: map[string]string{"com.docker.compose.project": "old-prod", "com.docker.compose.service": "x"}})
	f.hold = map[string]chan struct{}{"compose -p traefik-prod stop": make(chan struct{})}
	s, _, lines := shutdownSetup(t, f)
	s.bound = 200 * time.Millisecond
	if err := testfile.Write(s.record, shutdown.RecordText([]string{"0d", "9e"}), 0o600); err != nil {
		t.Fatal(err)
	}
	s.stop(context.Background())
	data, _ := os.ReadFile(s.record)
	if got := shutdown.ParseRecord(data); !slices.Contains(got, "0d") || slices.Contains(got, "9e") {
		t.Errorf("the record: %v, want old kept and gone dropped", got)
	}
	if len(*lines) != 1 || (*lines)[0].Result != activity.ResultFailed || !slices.Contains((*lines)[0].Down, "traefik-prod") {
		t.Errorf("the line: %+v, want failed with traefik-prod left", *lines)
	}
}

// A start goes through the stop's groups backwards, the lowest priority first, starting only
// the recorded containers that do not run, and, after each group but the last, waits until
// what it started of its waited projects is no longer starting; then it removes the record.
func TestShutdownStartsBackwards(t *testing.T) {
	t.Parallel()
	f := shutdownServer()
	s, _, lines := shutdownSetup(t, f)
	s.stop(context.Background())
	f.events, f.starting, f.polls, f.reads = nil, "starting", 3, 0
	s.start(context.Background())
	before := func(a, b string) {
		t.Helper()
		if ia, ib := f.at(a), f.at(b); ia < 0 || ib < 0 || ia > ib {
			t.Errorf("%q not before %q: %v", a, b, f.events)
		}
	}
	before("end compose -p shared-prod start -- db", "begin compose -p app-prod start -- app database")
	before("end compose -p app-prod start -- app database", "begin compose -p traefik-prod start -- traefik")
	before("end compose -p traefik-prod start -- traefik", "begin compose -p cloudflared-prod start -- cloudflared")
	before("end compose -p cloudflared-prod start -- cloudflared", "begin start 1c")
	if f.at("begin compose -p app-prod start -- app database") < 0 || f.reads < 3 {
		t.Errorf("no wait for health between groups: %d reads, %v", f.reads, f.events)
	}
	if slices.ContainsFunc(f.events, func(e string) bool { return strings.Contains(e, "cron") || strings.Contains(e, " e0") }) {
		t.Errorf("a container whose policy is no started again: %v", f.events)
	}
	if _, err := os.Stat(s.record); !os.IsNotExist(err) {
		t.Errorf("the record left after the start: %v", err)
	}
	if len(*lines) != 2 || (*lines)[1].Kind != activity.KindBoot || (*lines)[1].Result != activity.ResultOK {
		t.Errorf("the start's line: %+v", *lines)
	}
}

// A start takes the release lock of each of the deploy user's environments it starts, waiting
// for it at most its group's wait, said, and holds it while it starts the project: one still held
// then (a release under way) stays down and in the record, started neither by compose nor
// container by container. One an operation cut left its files in (a mark, a sync's record or
// files, a cut activation) starts container by container, as Docker's policy would have, so
// compose starts nothing its services depend on that the operation stopped. A project user's
// environment, whose lock is not the deploy user's, starts through compose.
func TestShutdownStartTakesTheReleaseLocks(t *testing.T) {
	t.Parallel()
	f := shutdownServer()
	s, out, _ := shutdownSetup(t, f)
	s.stop(context.Background())
	root := t.TempDir()
	env := func(name string, leftover string) string {
		dir := filepath.Join(root, name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if leftover != "" {
			if err := testfile.Write(filepath.Join(dir, leftover), []byte("x\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	bases := map[string]string{
		"app-prod": env("app", ""), "traefik-prod": env("traefik", ""), "whoami-prod": env("whoami", remote.SyncStateFile),
		"cloudflared-prod": env("cloudflared", remote.ActivatingFile), "shared-prod": env("shared", remote.SyncIncompleteFile),
		"shop-prod": env("shop", ""),
	}
	var mu sync.Mutex
	envs := ownEnvs(bases)
	s.envs = func(users []string) map[string]startEnv {
		m := envs(users)
		// shop-prod is devopsy-shop's, held as that user; blog-prod's user answers for no environment.
		if slices.Contains(users, "devopsy-shop") {
			m["shop-prod"] = startEnv{base: bases["shop-prod"], user: "devopsy-shop"}
		}
		return m
	}
	var heldAs []string
	s.holdAs = func(ctx context.Context, env startEnv, w boundedWait, log *report.Logger, h *envHold) {
		mu.Lock()
		heldAs = append(heldAs, env.user)
		mu.Unlock()
		l, waited, err := takeLockIn(ctx, filepath.Join(env.base, ".lock"), syscall.LOCK_EX, w, log)
		if err != nil {
			h.err = err
			return
		}
		h.release, h.cut, h.waited = func() { l.Close() }, cutKind(env.base), waited
	}
	held, err := pathlock.Take(filepath.Join(bases["app-prod"], ".lock"), "app", syscall.LOCK_EX, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	free := map[string]bool{}
	f.during = func(what string) {
		if p := strings.Fields(what); len(p) > 3 && p[0] == "compose" && p[3] == "start" && bases[p[2]] != "" {
			if lockFree(t, bases[p[2]]) {
				mu.Lock()
				free[p[2]] = true
				mu.Unlock()
			}
		}
	}
	// The lock app-prod's release holds outlasts the start's bound.
	f.events, s.wait, s.bound = nil, 300*time.Millisecond, 2*time.Second
	s.start(context.Background())
	if slices.ContainsFunc(f.events, func(e string) bool {
		return strings.Contains(e, "app-prod start") || strings.Contains(e, " a1") || strings.Contains(e, " ad")
	}) {
		t.Errorf("app-prod started while a release held its lock: %v", f.events)
	}
	data, _ := os.ReadFile(s.record)
	if got := shutdown.ParseRecord(data); !slices.Contains(got, "a1") || !slices.Contains(got, "ad") {
		t.Errorf("the record: %v, want app-prod's containers kept", got)
	}
	if !strings.Contains(out.String(), "waiting for app-prod's release lock") {
		t.Errorf("the lock's wait not said: %q", out.String())
	}
	for _, e := range []string{"begin start e1", "begin start cf", "begin start db", "begin compose -p traefik-prod start -- traefik", "begin compose -p shop-prod start -- web", "begin start b1"} {
		if f.at(e) < 0 {
			t.Errorf("no %q: %v", e, f.events)
		}
	}
	for _, p := range []string{"whoami-prod", "cloudflared-prod", "shared-prod"} {
		if f.at("begin compose -p "+p+" start -- "+strings.TrimSuffix(p, "-prod")) >= 0 || slices.ContainsFunc(f.events, func(e string) bool { return strings.HasPrefix(e, "begin compose -p "+p+" start") }) {
			t.Errorf("%s, left by a cut operation, started through compose: %v", p, f.events)
		}
	}
	if free["traefik-prod"] || free["shop-prod"] {
		t.Errorf("a project started without its release lock held: %v", free)
	}
	if !slices.Equal(heldAs, []string{"devopsy-shop"}) {
		t.Errorf("held as %v, want devopsy-shop's environment held as that user", heldAs)
	}
	if !lockFree(t, bases["traefik-prod"]) {
		t.Errorf("traefik-prod's release lock still held after the start")
	}
}

// ownEnvs is a start's envs of the deploy user's environments bases, by compose name.
func ownEnvs(bases map[string]string) func([]string) map[string]startEnv {
	return func([]string) map[string]startEnv {
		m := map[string]startEnv{}
		for name, base := range bases {
			m[name] = startEnv{base: base}
		}
		return m
	}
}

// lockFree says whether the release lock of the environment at base is free, taking it and
// letting it go when it is.
func lockFree(t *testing.T, base string) bool {
	t.Helper()
	busy := errors.New("busy")
	l, err := pathlock.Take(filepath.Join(base, ".lock"), base, syscall.LOCK_EX, func(_ string, try func() (bool, error)) error {
		if ok, err := try(); err != nil || ok {
			return err
		}
		return busy
	})
	if errors.Is(err, busy) {
		return false
	}
	if err != nil {
		t.Fatal(err)
	}
	l.Close()
	return true
}

// A start with no record does nothing, not even a line; with Docker not answering it keeps the
// record for the next start of Docker; cut, it keeps it for the stop that cut it.
func TestShutdownStartKeepsTheRecord(t *testing.T) {
	t.Parallel()
	f := shutdownServer()
	s, _, lines := shutdownSetup(t, f)
	s.start(context.Background())
	if len(f.events) != 0 || len(*lines) != 0 {
		t.Errorf("a start with no record: %v %+v", f.events, *lines)
	}
	s.stop(context.Background())
	f.notHere = true
	s.start(context.Background())
	if _, err := os.Stat(s.record); err != nil {
		t.Errorf("Docker not answering: the record went, %v", err)
	}
	f.notHere = false
	f.hold = map[string]chan struct{}{"compose -p app-prod start -- app database": make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		deadline := time.Now().Add(startWait)
		for f.at("begin compose -p app-prod start -- app database") < 0 && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		cancel()
	}()
	s.start(ctx)
	if _, err := os.Stat(s.record); err != nil {
		t.Errorf("a start cut: the record went, %v", err)
	}
}

// The hold as a project user (--door-hold), through the binary as sudo runs it, since its
// doorEnvironment clears the process's environment: it holds the environment's release lock
// until its stdin closes, saying "held" and what a cut left there; while another holds the lock
// it says "busy", and past its wait it exits doorHoldBusy, holding nothing.
func TestRunDoorHold(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	write(t, filepath.Join(base, remote.SyncIncompleteFile), "x\n", 0o600)
	hold := func(wait string) (*exec.Cmd, io.WriteCloser, *bufio.Reader) {
		t.Helper()
		c := exec.Command(binary, doorHoldFlag, base, wait)
		c.Env = []string{"PATH=/usr/bin:/bin"}
		in, err := c.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		out, err := c.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		return c, in, bufio.NewReader(out)
	}
	c, in, out := hold("1m")
	if line, err := out.ReadString('\n'); line != "held sync\n" {
		t.Errorf("the hold said %q (%v), want held and the sync's mark", line, err)
	}
	if lockFree(t, base) {
		t.Errorf("the release lock is free while the hold holds it")
	}
	in.Close()
	if err := c.Wait(); err != nil {
		t.Errorf("the hold, its stdin closed: %v", err)
	}
	if !lockFree(t, base) {
		t.Errorf("the release lock still held once the hold ended")
	}
	held, err := pathlock.Take(filepath.Join(base, ".lock"), "test", syscall.LOCK_EX, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	c, in, out = hold("1s")
	defer in.Close()
	if line, err := out.ReadString('\n'); line != "busy\n" {
		t.Errorf("the hold of a held lock said %q (%v), want busy", line, err)
	}
	if err := c.Wait(); exitCode(err) != doorHoldBusy {
		t.Errorf("the hold past its wait: %v, want exit %d", err, doorHoldBusy)
	}
}

// Every file --status reads as what a cut operation left (remote.CutLines) is one the start
// reads too (cutKind): a file only one of them knows would have the start bring up, through
// compose, what that operation stopped.
func TestShutdownCutKindReadsWhatStatusReads(t *testing.T) {
	t.Parallel()
	ms := regexp.MustCompile(`\$base/(\.devopsy[A-Za-z0-9._-]*)`).FindAllStringSubmatch(remote.CutLines("false", "false"), -1)
	if len(ms) == 0 {
		t.Fatal("CutLines reads no file of an environment's")
	}
	for _, m := range ms {
		base := t.TempDir()
		write(t, filepath.Join(base, m[1]), "x\n", 0o600)
		if cutKind(base) == "" {
			t.Errorf("%s, which --status reads as a cut's, is no cut to the start", m[1])
		}
	}
}
