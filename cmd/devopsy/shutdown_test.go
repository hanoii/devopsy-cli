package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"text/template"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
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

// failingShutdownDocker is fakeShutdownDocker with docker commands that fail.
type failingShutdownDocker struct {
	*fakeShutdownDocker
	fails []string
}

func newFailing(f *fakeShutdownDocker, fails ...string) failingShutdownDocker {
	return failingShutdownDocker{f, fails}
}

func (f failingShutdownDocker) run(ctx context.Context, args ...string) error {
	if slices.Contains(f.fails, strings.Join(args, " ")) {
		return errors.New("exit status 1")
	}
	return f.fakeShutdownDocker.run(ctx, args...)
}

// endedShutdownDocker is fakeShutdownDocker refusing a command whose context has ended, as
// exec.CommandContext does: the fake alone runs one all the same.
type endedShutdownDocker struct{ *fakeShutdownDocker }

func (f endedShutdownDocker) run(ctx context.Context, args ...string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return f.fakeShutdownDocker.run(ctx, args...)
}

// endingShutdownDocker is fakeShutdownDocker where the containers of ends stop running once
// the command after went through: what its start started ends on its own (a job done, exit 0),
// or is stopped by hand while the start goes on.
type endingShutdownDocker struct {
	*fakeShutdownDocker
	after string
	ends  []string
}

func (f endingShutdownDocker) run(ctx context.Context, args ...string) error {
	err := f.fakeShutdownDocker.run(ctx, args...)
	if err == nil && strings.Join(args, " ") == f.after {
		f.mu.Lock()
		for _, c := range f.cs {
			if slices.Contains(f.ends, c.ID) {
				c.Running = false
			}
		}
		f.mu.Unlock()
	}
	return err
}

// awaitEvent polls f's events for event for at most bound, and says whether it came.
func awaitEvent(f *fakeShutdownDocker, event string, bound time.Duration) bool {
	deadline := time.Now().Add(bound)
	for f.at(event) < 0 {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
	return true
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

// A project's stop that fails is said as a stop that failed ("did not stop"), never in a start's
// words.
func TestShutdownStopSaysAStopFailed(t *testing.T) {
	t.Parallel()
	f := shutdownServer()
	s, out, _ := shutdownSetup(t, f)
	s.docker = newFailing(f, "compose -p app-prod stop")
	s.stop(context.Background())
	if !strings.Contains(out.String(), "app-prod did not stop") {
		t.Errorf("a failed stop not said as one:\n%s", out.String())
	}
}

// The containers of no project and the one-offs never wait for a project user's project given no
// priority, at the stop or at the start: its stop_grace_period, or a start held on its
// healthchecks, would hold them to the step's bound.
func TestShutdownLooseNotHeldByAProjectUser(t *testing.T) {
	t.Parallel()
	t.Run("stop", func(t *testing.T) {
		t.Parallel()
		f := shutdownServer()
		release := make(chan struct{})
		f.hold = map[string]chan struct{}{"compose -p blog-prod stop": release}
		s, _, _ := shutdownSetup(t, f)
		done := make(chan struct{})
		go func() { s.stop(context.Background()); close(done) }()
		began := awaitEvent(f, "begin stop 1c e0", 3*time.Second)
		close(release)
		<-done
		if !began {
			t.Errorf("the loose containers' stop waited for the blog's: %v", f.events)
		}
	})
	t.Run("start", func(t *testing.T) {
		t.Parallel()
		f := shutdownServer()
		s, _, lines := shutdownSetup(t, f)
		s.stop(context.Background())
		release := make(chan struct{})
		f.mu.Lock()
		f.events, f.hold = nil, map[string]chan struct{}{"compose -p blog-prod start -- web": release}
		f.mu.Unlock()
		done := make(chan struct{})
		go func() { s.start(context.Background()); close(done) }()
		began := awaitEvent(f, "begin start 1c", 3*time.Second)
		close(release)
		<-done
		if !began {
			t.Errorf("the loose containers' start waited for the blog's: %v", f.events)
		}
		if len(*lines) != 2 || (*lines)[1].Kind != activity.KindBoot {
			t.Errorf("the start's line: %+v", *lines)
		}
	})
}

// Whatever the step's own stops stop and Docker would have brought back is in the record: a
// container that starts once the record was written, before its project's stop (here an app's,
// while the proxy still stops), is recorded too.
func TestShutdownStopRecordsWhatStartsBeforeItsProjectsStop(t *testing.T) {
	t.Parallel()
	f := shutdownServer()
	release := make(chan struct{})
	f.hold = map[string]chan struct{}{"compose -p traefik-prod stop": release}
	s, _, _ := shutdownSetup(t, f)
	// A writer the step's goroutines, one a project, may write at once.
	s.log = report.New(&lockedBuffer{}, false, 0)
	done := make(chan struct{})
	go func() { s.stop(context.Background()); close(done) }()
	began := awaitEvent(f, "begin compose -p traefik-prod stop", startWait)
	// The proxy still stops, the apps' group not begun: a container of an app starts.
	f.mu.Lock()
	f.cs = append(f.cs, sc("a9", "app-prod", "app", "unless-stopped"))
	f.mu.Unlock()
	close(release)
	<-done
	if !began {
		t.Fatalf("the proxy's stop never began: %v", f.events)
	}
	late, err := f.containers(context.Background(), []string{"a9"})
	if err != nil || len(late) != 1 {
		t.Fatalf("the late container: %+v, %v", late, err)
	}
	data, _ := os.ReadFile(s.record)
	if kept := shutdown.ParseRecord(data); !late[0].Running && !slices.Contains(kept, "a9") {
		t.Errorf("a9 was stopped by its project's stop and is not in the record %v: nothing starts it after the boot", kept)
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

// A stop's line fits the activity log however many projects it left: what it lists of them is
// capped as what it changed is, the rest counted.
func TestShutdownLineFitsTheLogWhateverItLeft(t *testing.T) {
	t.Parallel()
	f := &fakeShutdownDocker{}
	for i := range 300 {
		f.cs = append(f.cs, sc(fmt.Sprintf("%012x", i), fmt.Sprintf("project-%03d-prod", i), "web", "unless-stopped"))
	}
	s, _, lines := shutdownSetup(t, f)
	// A writer the step's goroutines, one a project, may write at once.
	s.log = report.New(&lockedBuffer{}, false, 0)
	s.docker = endedShutdownDocker{f}
	// Cut as it begins: every project is left for the system to kill.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.stop(ctx)
	if len(*lines) != 1 || len((*lines)[0].Down)+(*lines)[0].DownMore+len((*lines)[0].Changed)+(*lines)[0].More != 300 {
		t.Fatalf("the stop's line: %+v, want the 300 projects left", *lines)
	}
	if _, err := activity.Encode((*lines)[0], time.Now(), activity.MaxLine); err != nil {
		t.Errorf("the log refuses the stop's line: %v", err)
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

// A start takes a project's priority from its recorded containers, those Docker brought back
// (restart: always) included: a proxy whose labelled service runs again starts after the apps, as
// it stopped before them.
func TestShutdownStartTakesARunningContainersPriority(t *testing.T) {
	t.Parallel()
	f := &fakeShutdownDocker{cs: []*shutdown.Container{
		sc("b0", "proxy-prod", "proxy", "always", shutdown.PriorityLabel+"=100"),
		sc("b1", "proxy-prod", "sidecar", "unless-stopped"),
		sc("a1", "app-prod", "app", "unless-stopped"),
	}}
	s, _, _ := shutdownSetup(t, f)
	s.stop(context.Background())
	release := make(chan struct{})
	f.mu.Lock()
	f.cs[0].Running = true // Docker brings back an always container at its start
	f.events, f.hold = nil, map[string]chan struct{}{"compose -p app-prod start -- app": release}
	f.mu.Unlock()
	done := make(chan struct{})
	go func() { s.start(context.Background()); close(done) }()
	awaitEvent(f, "begin compose -p proxy-prod start -- sidecar", time.Second)
	close(release)
	<-done
	if ia, ip := f.at("end compose -p app-prod start -- app"), f.at("begin compose -p proxy-prod start -- sidecar"); ia < 0 || ip < 0 || ip < ia {
		t.Errorf("the proxy's project started before the apps it stopped after: %v", f.events)
	}
}

// A start hands compose its service names after "--", so none is read as a flag (a service named
// --dry-run, a valid compose name, would make the start a dry run).
func TestShutdownStartServicesNeverFlags(t *testing.T) {
	t.Parallel()
	f := &fakeShutdownDocker{cs: []*shutdown.Container{
		sc("a1", "shop-prod", "--dry-run", "unless-stopped"),
		sc("a2", "shop-prod", "web", "unless-stopped"),
	}}
	s, _, _ := shutdownSetup(t, f)
	s.stop(context.Background())
	f.mu.Lock()
	f.events = nil
	f.mu.Unlock()
	s.start(context.Background())
	for _, e := range f.events {
		what, ok := strings.CutPrefix(e, "begin compose -p shop-prod start ")
		if !ok {
			continue
		}
		if args := strings.Fields(what); len(args) == 0 || args[0] != "--" {
			t.Errorf("the service names reach compose where it reads flags: %q", e)
		}
	}
}

// The start's wait for a group says its bound in words, as every other wait's does, never as Go
// writes a duration.
func TestShutdownStartSaysItsWaitInWords(t *testing.T) {
	t.Parallel()
	f := shutdownServer()
	s, _, _ := shutdownSetup(t, f)
	s.stop(context.Background())
	// A writer the test reads while the step's goroutines write it.
	var out lockedBuffer
	s.log = report.New(&out, false, 0)
	release := make(chan struct{})
	f.mu.Lock()
	f.hold = map[string]chan struct{}{"compose -p shared-prod start -- db": release}
	f.mu.Unlock()
	done := make(chan struct{})
	go func() { s.start(context.Background()); close(done) }()
	for deadline := time.Now().Add(startWait); !strings.Contains(out.String(), "waiting for the start of shared-prod") && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	close(release)
	<-done
	words := regexp.MustCompile(`waiting for the start of shared-prod, up to (a minute|a second|[0-9]+ (minutes|seconds))\n`)
	if said := out.String(); !words.MatchString(said) {
		t.Errorf("the wait's bound, a minute here, is not said in words:\n%s", said)
	}
}

// One project whose compose start hangs (waiting on a dependency's health inside a long
// start_period) never keeps the groups after it from starting: the proxy runs once the start ended.
// The hung start is let go as soon as the proxy's began.
func TestShutdownStartNotHeldByOneProject(t *testing.T) {
	t.Parallel()
	f := shutdownServer()
	s, _, _ := shutdownSetup(t, f)
	s.stop(context.Background())
	hung := make(chan struct{})
	f.hold = map[string]chan struct{}{"compose -p app-prod start -- app database": hung}
	s.docker = endedShutdownDocker{f}
	s.wait, s.bound = 20*time.Millisecond, 2*time.Second
	ended := make(chan struct{})
	go func() {
		defer close(hung)
		for f.at("begin compose -p traefik-prod start -- traefik") < 0 {
			select {
			case <-ended:
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	}()
	s.start(context.Background())
	close(ended)
	proxy, err := f.containers(context.Background(), []string{"7f"})
	if err != nil || len(proxy) != 1 {
		t.Fatalf("the proxy's container: %+v, %v", proxy, err)
	}
	if !proxy[0].Running {
		t.Errorf("the proxy is down after a start in which another project's start hung to the bound: %v", f.events)
	}
}

// A container the stop stopped is never left down with nothing to start it again: a project compose
// refuses to start (a dependency unhealthy at boot) is started container by container, as Docker's
// policy would have, and what still does not start stays in the record (W0017), the line failed
// naming its project.
func TestShutdownStartLeavesNoneDownForGood(t *testing.T) {
	t.Parallel()
	for name, fails := range map[string][]string{
		"compose refuses":      {"compose -p app-prod start -- app database"},
		"each container fails": {"compose -p app-prod start -- app database", "start a1 ad"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := shutdownServer()
			s, _, lines := shutdownSetup(t, f)
			s.stop(context.Background())
			s.docker = newFailing(f, fails...)
			s.start(context.Background())
			record, _ := os.ReadFile(s.record)
			kept := shutdown.ParseRecord(record)
			app, err := f.containers(context.Background(), []string{"a1"})
			if err != nil || len(app) != 1 {
				t.Fatalf("the app's container: %+v, %v", app, err)
			}
			if app[0].Running == slices.Contains(kept, "a1") {
				t.Errorf("the app's container running %v, the record %v: want it running or kept", app[0].Running, kept)
			}
			boot := (*lines)[len(*lines)-1]
			if !app[0].Running && (boot.Result != activity.ResultFailed || !slices.Contains(boot.Down, "app-prod")) {
				t.Errorf("the boot line: %+v, want failed naming app-prod", boot)
			}
		})
	}
}

// What the start started leaves the record, whatever it does next (a job with on-failure that ends
// on its own, a service stopped by hand while the start goes on), and the line is ok with nothing
// down: the record is for what the shutdown stopped and no start brought back.
func TestShutdownStartKeepsOnlyWhatDidNotStart(t *testing.T) {
	t.Parallel()
	f := &fakeShutdownDocker{cs: []*shutdown.Container{
		sc("a1", "app-prod", "app", "unless-stopped"),
		sc("b1", "job-prod", "job", "on-failure"),
	}}
	s, _, lines := shutdownSetup(t, f)
	s.stop(context.Background())
	// A writer the step's goroutines may write at once.
	s.log = report.New(&lockedBuffer{}, false, 0)
	s.docker = endingShutdownDocker{f, "compose -p job-prod start -- job", []string{"b1"}}
	s.start(context.Background())
	if !slices.Contains(f.events, "end compose -p job-prod start -- job") {
		t.Fatalf("the job's start did not go through: %v", f.events)
	}
	if data, err := os.ReadFile(s.record); err == nil {
		t.Errorf("the record keeps %v, started and ended since: W0017 until the container is removed, and started again at every start of Docker", shutdown.ParseRecord(data))
	}
	if boot := (*lines)[len(*lines)-1]; boot.Kind != activity.KindBoot || boot.Result != activity.ResultOK || len(boot.Down) != 0 {
		t.Errorf("the boot line: %+v, want ok with nothing down", boot)
	}
}

// A start removes the record of a stop that had nothing to record (only containers whose policy is
// no running), so --server-info says no W0017 for it.
func TestShutdownStartRemovesAnEmptyRecord(t *testing.T) {
	t.Parallel()
	f := &fakeShutdownDocker{cs: []*shutdown.Container{sc("a0", "app-prod", "cron", "no")}}
	s, _, _ := shutdownSetup(t, f)
	s.stop(context.Background())
	s.start(context.Background())
	if _, err := os.Stat(s.record); !os.IsNotExist(err) {
		t.Errorf("a record of nothing left after the start (%v): W0017 for good", err)
	}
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

// A start that found a record says how it ended in the activity log, whatever ended it (Docker not
// answering, a cut): its boot line, never ok.
func TestShutdownStartWritesItsLineHoweverItEnds(t *testing.T) {
	t.Parallel()
	t.Run("Docker not answering", func(t *testing.T) {
		t.Parallel()
		f := shutdownServer()
		s, _, lines := shutdownSetup(t, f)
		s.stop(context.Background())
		f.notHere = true
		s.start(context.Background())
		if len(*lines) != 2 || (*lines)[1].Kind != activity.KindBoot || (*lines)[1].Result == activity.ResultOK {
			t.Errorf("the start with Docker not answering wrote no boot line that says so: %+v", *lines)
		}
	})
	// Cut while it starts app-prod: no group after begins, nothing says it goes on, and app-prod
	// is named as the start the cut ended, never as one that did not start.
	t.Run("cut", func(t *testing.T) {
		t.Parallel()
		f := shutdownServer()
		s, out, lines := shutdownSetup(t, f)
		s.docker = endedShutdownDocker{f}
		s.stop(context.Background())
		hold := "compose -p app-prod start -- app database"
		f.mu.Lock()
		f.hold = map[string]chan struct{}{hold: make(chan struct{})}
		f.mu.Unlock()
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			awaitEvent(f, "begin "+hold, startWait)
			cancel()
		}()
		s.start(ctx)
		cancel()
		if len(*lines) != 2 || (*lines)[1].Kind != activity.KindBoot || (*lines)[1].Result != activity.ResultCut || !slices.Contains((*lines)[1].Down, "app-prod") {
			t.Errorf("the start a shutdown cut wrote no boot line that says so, app-prod the start it cut: %+v", *lines)
		}
		f.mu.Lock()
		events := slices.Clone(f.events)
		f.mu.Unlock()
		for _, later := range []string{"traefik-prod", "cloudflared-prod", "shop-prod"} {
			if slices.ContainsFunc(events, func(e string) bool { return strings.HasPrefix(e, "begin compose -p "+later+" start") }) {
				t.Errorf("%s, a group after the cut, began: %v", later, events)
			}
		}
		said := out.String()
		if strings.Contains(said, "going on") || strings.Contains(said, "did not start") || !strings.Contains(said, "| it was starting app-prod\n") {
			t.Errorf("the cut start said it went on, or a start the cut ended as one that did not start:\n%s", said)
		}
	})
}

// A boot line with nothing started and nothing down (every recorded container back with Docker, or
// gone) ends with no empty list after its colon.
func TestShutdownBootLineWithNothingStartedListsNothing(t *testing.T) {
	t.Parallel()
	k, _ := activity.KindOf(activity.KindBoot)
	if w := k.Words(activity.Line{Kind: activity.KindBoot}); strings.HasSuffix(w, ": ") {
		t.Errorf("an empty list: %q", w)
	}
}

// inspected is a container as Docker's CLI holds it for an inspect's --format, the fields
// containerFormat reads, named and tagged as Docker's own type is (container.InspectResponse):
// the id is the field ID, Id only in its JSON, and a container with no healthcheck has no
// Health, the key left out of its JSON.
type inspected struct {
	ID    string `json:"Id"`
	State struct {
		Running bool
		Health  *inspectedHealth `json:",omitempty"`
	}
	HostConfig struct {
		RestartPolicy struct{ Name string }
	}
	Config struct{ Labels map[string]string }
}

type inspectedHealth struct{ Status string }

// dockerFormats is format run over c the way Docker's CLI runs an inspect's --format
// (docker/cli's inspect.TemplateInspector): against its typed object first and, when that
// fails (a name that is no field of it), against the object's raw JSON, where a key that is
// not there is an error, the one its stderr then says as "template parsing error".
func dockerFormats(format string, c inspected) (string, error) {
	tmpl, err := template.New("").Funcs(template.FuncMap{"json": func(v any) (string, error) {
		b, err := json.Marshal(v)
		return string(b), err
	}}).Parse(format)
	if err != nil {
		return "", err
	}
	var typed strings.Builder
	if err := tmpl.Execute(&typed, c); err == nil {
		return typed.String(), nil
	}
	data, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	var raw any
	if err := json.Unmarshal(data, &raw); err != nil {
		return "", err
	}
	var out strings.Builder
	if err := tmpl.Option("missingkey=error").Execute(&out, raw); err != nil {
		return "", fmt.Errorf("template parsing error: %w", err)
	}
	return out.String(), nil
}

// The step's inspect (containerFormat) reads a container with no healthcheck, and one with, as
// Docker's CLI runs its format: against the typed object, else against the raw JSON, where a key
// missing (State.Health, with no healthcheck) fails.
func TestShutdownReadsAContainerWithNoHealthcheck(t *testing.T) {
	t.Parallel()
	plain := inspected{ID: "0a1b"}
	plain.State.Running = true
	plain.HostConfig.RestartPolicy.Name = "unless-stopped"
	plain.Config.Labels = map[string]string{"com.docker.compose.project": "app-prod", shutdown.PriorityLabel: "100"}
	checked := plain
	checked.ID = "0c2d"
	checked.State.Health = &inspectedHealth{Status: "starting"}
	for name, c := range map[string]struct {
		c      inspected
		health string
	}{"no healthcheck": {plain, ""}, "a healthcheck": {checked, "starting"}} {
		line, err := dockerFormats(containerFormat, c.c)
		if err != nil {
			t.Errorf("%s: docker inspect fails on the step's format: %v", name, err)
			continue
		}
		cs, err := parseShutdownContainers([]byte(line + "\n"))
		if err != nil || len(cs) != 1 {
			t.Errorf("%s: %q read as %+v (%v), want one container", name, line, cs, err)
			continue
		}
		if got := cs[0]; got.ID != c.c.ID || !got.Running || got.Restart != "unless-stopped" || got.Health != c.health || got.Project() != "app-prod" || got.Labels[shutdown.PriorityLabel] != "100" {
			t.Errorf("%s: read as %+v, want its id, running, unless-stopped, health %q and its labels", name, got, c.health)
		}
	}
}
