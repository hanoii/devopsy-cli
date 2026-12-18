package main

import (
	"context"
	"errors"
	"github.com/hanoii/devopsy-cli/internal/setup"
	"os"
	"os/exec"
	"path/filepath"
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
		projectUser: func(u string) bool { return u == "devopsy-blog" || u == "devopsy-shop" },
		log:         report.New(&out, false, 0),
		line: func(l activity.Line) {
			mu.Lock()
			defer mu.Unlock()
			lines = append(lines, l)
		},
		bound: time.Minute, wait: time.Minute, every: 10 * time.Millisecond, lockWait: time.Minute,
		gate: filepath.Join(dir, "closed"),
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

// cutEnvs makes an environment's directory under root for each compose name, with what an
// operation cut there left (a file's name, "" for none), and gives them as a step's bases.
func cutEnvs(t *testing.T, root string, envs map[string]string) map[string]string {
	t.Helper()
	bases := map[string]string{}
	for name, leftover := range envs {
		dir := filepath.Join(root, name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if leftover != "" {
			write(t, filepath.Join(dir, leftover), "2026-01-01T00:00:00Z\tcopy\tvm1:prod\n", 0o600)
		}
		bases[name] = dir
	}
	return bases
}

// The stop closes the gate before anything, then waits for the operations under way in the
// deploy user's environments, holding their locks while it stops: one still under way past its
// wait owns its environment, whose containers it leaves running, out of the record.
func TestShutdownStopWaitsForTheChangesUnderWay(t *testing.T) {
	t.Parallel()
	f := shutdownServer()
	s, out, _ := shutdownSetup(t, f)
	bases := cutEnvs(t, t.TempDir(), map[string]string{"app-prod": "", "traefik-prod": ""})
	s.bases = func() (map[string]string, error) { return bases, nil }
	s.lockWait = 300 * time.Millisecond
	release, err := pathlock.Take(filepath.Join(bases["app-prod"], ".lock"), "app", syscall.LOCK_EX, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer release.Close()
	var mu sync.Mutex
	free := false
	f.during = func(what string) {
		if strings.HasPrefix(what, "compose -p traefik-prod stop") && lockFree(t, bases["traefik-prod"]) {
			mu.Lock()
			free = true
			mu.Unlock()
		}
	}
	s.stop(context.Background())
	if !gateClosed(s.gate) {
		t.Errorf("the gate open after the stop")
	}
	if !strings.Contains(out.String(), "waiting for the releases and other changes under way") {
		t.Errorf("the wait not said:\n%s", out.String())
	}
	data, _ := os.ReadFile(s.record)
	got := shutdown.ParseRecord(data)
	if slices.Contains(got, "a1") || !slices.Contains(got, "7f") {
		t.Errorf("the record %v: want app-prod's left out, its release under way, and traefik-prod's in", got)
	}
	// Left running, Docker's policy brings it back: stopped, it would be stopped by hand,
	// with no record to start it.
	if f.at("begin compose -p app-prod stop") >= 0 {
		t.Errorf("app-prod stopped, its release under way: %v", f.events)
	}
	if !gateMarked(s.gate) {
		t.Errorf("the gate not marked once the record was written")
	}
	if free {
		t.Errorf("traefik-prod stopped without its release lock held")
	}
}

// Where an operation was cut, a compose start would start what it stopped. At the start after a
// shutdown (the gate closed), a deploy user's project there starts container by container, the
// cut from before the shutdown; a project user's, whose operations the stop did not wait for,
// stays down and leaves the record, as does one whose cut nothing tells (kept in the record).
// At a later start (the gate open: a record left, an operation since), a cut keeps any project
// down and out of the record. The start opens the gate.
func TestShutdownStartWhereAnOperationWasCut(t *testing.T) {
	t.Parallel()
	f := shutdownServer()
	s, out, _ := shutdownSetup(t, f)
	bases := cutEnvs(t, t.TempDir(), map[string]string{
		"app-prod": "", "traefik-prod": "", "whoami-prod": remote.SyncStartedFile, "shared-prod": remote.SyncIncompleteFile,
	})
	s.bases = func() (map[string]string, error) { return bases, nil }
	s.cutAs = func(_ context.Context, user, name string) (string, error) {
		if user == "devopsy-shop" && name == "shop-prod" {
			return cutSync, nil
		}
		return "", errors.New("no environment of " + user + "'s was found for " + name)
	}
	s.stop(context.Background())
	f.events = nil
	s.start(context.Background())
	if gateClosed(s.gate) {
		t.Errorf("the gate still closed after the start")
	}
	for _, e := range []string{"begin start e1", "begin start db", "begin compose -p traefik-prod start -- traefik", "begin compose -p app-prod start -- app database"} {
		if f.at(e) < 0 {
			t.Errorf("no %q: %v", e, f.events)
		}
	}
	for _, p := range []string{"whoami-prod", "shared-prod", "shop-prod", "blog-prod"} {
		if slices.ContainsFunc(f.events, func(e string) bool { return strings.HasPrefix(e, "begin compose -p "+p+" ") }) {
			t.Errorf("%s started through compose: %v", p, f.events)
		}
	}
	if f.at("begin start 5b") >= 0 || f.at("begin start b1") >= 0 {
		t.Errorf("a project user's project started where a cut was, or nothing told: %v", f.events)
	}
	data, _ := os.ReadFile(s.record)
	if got := shutdown.ParseRecord(data); !slices.Equal(got, []string{"b1"}) {
		t.Errorf("the record %v, want only blog-prod's, whose cut nothing told\n%s", got, out.String())
	}

	// A later start, the gate open: what the record keeps, its environment cut since, stays down.
	if err := testfile.Write(s.record, []byte("e1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.cs[6].Running = false
	f.events = nil
	s.start(context.Background())
	if len(f.events) != 0 {
		t.Errorf("a later start acted where a cut was: %v", f.events)
	}
	if _, err := os.Stat(s.record); !os.IsNotExist(err) {
		t.Errorf("the record kept whoami-prod, left to its cut's settling: %v", err)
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
	if _, err := os.Stat(s.record); err != nil || !gateClosed(s.gate) {
		t.Errorf("Docker not answering: the record went (%v), or the gate opened (%v)", err, !gateClosed(s.gate))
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
	if _, err := os.Stat(s.record); err != nil || !gateClosed(s.gate) {
		t.Errorf("a start cut: the record went (%v), or the gate opened (%v)", err, !gateClosed(s.gate))
	}
	// With no record, the start opens the gate a stop closed.
	if err := os.Remove(s.record); err != nil {
		t.Fatal(err)
	}
	s.start(context.Background())
	if gateClosed(s.gate) {
		t.Errorf("a start with no record left the gate closed")
	}
}

// What a cut left, as --status reads it (remote.CutLines, run by sweepState): a sync's mark or
// files, a stop record's services, a cut activation's mark on the release current, never one
// cut before its switch.
func TestShutdownCutKind(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ file, text, want string }{
		{remote.SyncIncompleteFile, "2026-01-01T00:00:00Z\tcopy\tvm1:prod\n", cutSync},
		{remote.SyncStartedFile, "x\n", cutSync},
		{remote.SyncTakenFile, "x\n", cutSync},
		{remote.SyncStateFile, "stop db op1\n", cutStops},
		{remote.ActivatingFile, "r1\tx\n", cutRelease},
		{remote.ActivatingFile, "r2\tx\n", ""},
		{"", "", ""},
	} {
		base := t.TempDir()
		if err := os.MkdirAll(filepath.Join(base, "releases", "r1", remote.CodeDir), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join("releases", "r1", remote.CodeDir), filepath.Join(base, "current")); err != nil {
			t.Fatal(err)
		}
		if c.file != "" {
			write(t, filepath.Join(base, c.file), c.text, 0o600)
		}
		if got, err := cutKind(base); err != nil || got != c.want {
			t.Errorf("%s %q: %q, want %q", c.file, c.text, got, c.want)
		}
	}
}

// A script's wait for the shutdown's gate (ShutdownGateFlag), through the binary: said while the
// gate, or the hold beside it of the user it runs as (userGate), is closed, ended once it opens.
func TestShutdownGateWaitEndsWhenItOpens(t *testing.T) {
	t.Parallel()
	me, err := currentUser()
	if err != nil {
		t.Fatal(err)
	}
	for _, own := range []bool{false, true} {
		host := t.TempDir()
		gate := filepath.Join(host, setup.ShutdownGate)
		if own {
			gate = userGate(gate, me.Username)
		}
		write(t, gate, "", 0o644)
		gateWaitEnds(t, host, gate, me.Username)
	}
}

// gateWaitEnds runs the gate's wait on host for user, closed by gate, and checks it is said, then
// ends once gate opens.
func gateWaitEnds(t *testing.T, host, gate, user string) {
	t.Helper()
	cmd := exec.Command(binary, remote.ShutdownGateFlag, user)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + host, remote.HostRootEnv + "=" + host}
	var out lockedBuffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- cmd.Wait() }()
	for deadline := time.Now().Add(startWait); !strings.Contains(out.String(), "waiting for this server's start after its shutdown"); {
		select {
		case err := <-ended:
			t.Fatalf("the wait ended (%v) with the gate closed:\n%s", err, out.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("the wait not said:\n%s", out.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := os.Remove(gate); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-ended:
		if err != nil {
			t.Errorf("the wait, the gate open: %v\n%s", err, out.String())
		}
	case <-time.After(startWait):
		cmd.Process.Kill()
		t.Errorf("the wait did not end once the gate opened:\n%s", out.String())
	}
}

// A start with no shutdown before it (a record left, Docker restarted or --server-setup run for
// it) finds the gate open: it closes it while it starts, so no change begins under its starts,
// and opens it as it ends.
func TestShutdownStartHoldsChangesOffWithNoShutdownBefore(t *testing.T) {
	t.Parallel()
	f := shutdownServer()
	s, out, _ := shutdownSetup(t, f)
	for _, c := range f.cs {
		if c.ID == "e1" {
			c.Running = false
		}
	}
	if err := testfile.Write(s.record, shutdown.RecordText([]string{"e1"}), 0o600); err != nil {
		t.Fatal(err)
	}
	hung := make(chan struct{})
	f.mu.Lock()
	f.hold = map[string]chan struct{}{"compose -p whoami-prod start -- whoami": hung}
	f.mu.Unlock()
	done := make(chan struct{})
	go func() { s.start(context.Background()); close(done) }()
	started := awaitEvent(f, "begin compose -p whoami-prod start -- whoami", startWait)
	closed := gateClosed(s.gate)
	close(hung)
	<-done
	if !started || !closed || gateClosed(s.gate) {
		t.Errorf("whoami-prod's start began %v, the gate closed under it %v, closed after %v: want it closed while it starts, then open\n%s", started, closed, gateClosed(s.gate), out.String())
	}
}

// --reboot opens again only the gate it closed, as it closed it: one found closed is a stop's or
// a start's, and one a stop closed since as its own is that shutdown's. A stop keeps a gate found
// marked as it is: closed since its record was written, no operation ran since.
func TestShutdownGateKeepsWhoClosedIt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	link, gate := filepath.Join(dir, "boot.service"), filepath.Join(dir, "closed")
	write(t, link, "", 0o644)
	if closed, err := closeForReboot(gate, link); !closed || err != nil || !gateClosed(gate) {
		t.Fatalf("--reboot's close of an open gate: %v, %v", closed, err)
	}
	if marked, err := closeForStop(gate, link); marked || err != nil {
		t.Fatalf("the stop's close of --reboot's gate: marked %v, %v", marked, err)
	}
	if err := openRebootGate(gate); err != nil || !gateClosed(gate) {
		t.Errorf("--reboot opened a gate the stop closed since as its own (%v)", err)
	}
	if closed, err := closeForReboot(gate, link); closed || err != nil {
		t.Errorf("--reboot took a gate it found closed for its own: %v, %v", closed, err)
	}
	if err := markGate(gate); err != nil {
		t.Fatal(err)
	}
	if marked, err := closeForStop(gate, link); !marked || err != nil || !gateMarked(gate) {
		t.Errorf("the stop's close of a marked gate: marked %v, still marked %v, %v", marked, gateMarked(gate), err)
	}
}
