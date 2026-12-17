package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/setup"
	"github.com/hanoii/devopsy-cli/internal/shutdown"
)

// The step's bounds: the stop's, within its unit's TimeoutStopSec (5 minutes), so it writes its
// line before systemd ends it; the start's, within its unit's TimeoutStartSec (15 minutes); and
// how long the start waits for a group to be healthy before it starts the next.
const (
	shutdownStopBound  = 4*time.Minute + 30*time.Second
	shutdownStartBound = 14 * time.Minute
	shutdownGroupWait  = 2 * time.Minute
)

// shutdownGrace is how long a docker or compose command the step ends has between its SIGTERM
// and its SIGKILL.
const shutdownGrace = 5 * time.Second

// shutdownDocker is what the step asks of Docker, replaceable in tests.
type shutdownDocker interface {
	// info is docker info's answer.
	info() remote.DockerFacts
	// containers reads ids, the running ones when ids is nil; an id gone is none.
	containers(ids []string) ([]shutdown.Container, error)
	// run runs docker with args (compose -p <name> stop, stop <id>...), ended with ctx.
	run(ctx context.Context, args ...string) error
}

// shutdownStep is one run of the step, with what it reads and where it writes.
type shutdownStep struct {
	docker shutdownDocker
	// record is the record's file, bootLink the boot unit's link a stop checks.
	record, bootLink string
	// given is the shutdown priority the server's admin gave a project user, nil for none.
	given func(user string) *int
	log   *report.Logger
	line  func(activity.Line)
	// bound is the run's, wait the start's per group, every how often it looks.
	bound, wait, every time.Duration
}

// runShutdownStep implements the hidden ShutdownStepFlag stop|start, run as the deploy user by
// the units --server-setup puts: stop at the system's shutdown, before Docker's stop; start
// after each start of Docker. It always exits 0 once its word reads: a failed start would leave
// its unit failed, and a failed stop changes nothing systemd does next.
func runShutdownStep(args []string) int {
	if len(args) != 1 || (args[0] != "stop" && args[0] != "start") {
		return usage(nil, cli.WordsError(remote.ShutdownStepFlag, args, "stop|start"))
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	h := deployUserHost()
	s := shutdownStep{
		docker: execDocker{}, record: setup.ShutdownRecordPath(remote.UserConfigFile()), bootLink: h.path(setup.BootUnitLink),
		given: givenPriorities(), log: report.Default(), line: func(l activity.Line) { activityLog().Append(l) },
		bound: shutdownStopBound, wait: shutdownGroupWait, every: time.Second,
	}
	if args[0] == "start" {
		s.bound = shutdownStartBound
		s.start(ctx)
		return 0
	}
	s.stop(ctx)
	return 0
}

// givenPriorities reads the project users' entries once: a config that does not read gives none
// a priority, said, so their projects stop at 0, not waited for.
func givenPriorities() func(user string) *int {
	d, err := remote.ServerDoor()
	if err != nil {
		report.Default().Warn("the project users' entries did not read, so their projects stop at priority 0: " + report.Default().Words(err))
		return func(string) *int { return nil }
	}
	if d == nil {
		return func(string) *int { return nil }
	}
	return func(user string) *int { return d.Users[user].ShutdownPriority }
}

// stop stops the projects running, group by group, the highest priority first, each project by
// its compose order, after recording what it will stop: a record that does not write stops
// nothing. It stops nothing where no start would follow it (the boot unit not enabled) or
// Docker is not this host's or does not answer.
func (s shutdownStep) stop(ctx context.Context) {
	l := activityLine(activity.KindShutdown, activity.PhaseEnd)
	took := s.took(&l)
	refuse := func(why string) {
		s.log.Warn("nothing stopped for the server's shutdown: " + why)
		l.Result = activity.ResultRefused
		took()
		s.line(l)
	}
	if _, err := os.Lstat(s.bootLink); err != nil {
		refuse(setup.BootUnit + " is not enabled, so nothing would start the containers again")
		return
	}
	if d := s.docker.info(); !dockerHere(d) {
		refuse("Docker does not answer as this server's")
		return
	}
	running, err := s.docker.containers(nil)
	if err != nil {
		refuse(s.log.Words(err))
		return
	}
	var earlier []shutdown.Container
	if ids := s.readRecord(); len(ids) > 0 {
		if earlier, err = s.docker.containers(ids); err != nil {
			refuse("the record of an earlier shutdown did not read: " + s.log.Words(err))
			return
		}
	}
	if err := setup.WriteFile(s.record, shutdown.RecordText(shutdown.Record(running, earlier)), 0o600); err != nil {
		refuse("the record of what to start again was not written: " + s.log.Words(err))
		return
	}
	groups, loose := shutdown.Plan(running, s.given)
	ctx, cancel := context.WithTimeout(ctx, s.bound)
	defer cancel()
	stopped, left := s.each(ctx, groups, false, func(ctx context.Context, p shutdown.Project) error {
		return s.docker.run(ctx, "compose", "-p", p.Name, "stop")
	})
	if len(loose) > 0 {
		if err := s.docker.run(ctx, append([]string{"stop"}, loose...)...); err != nil {
			s.log.Warn("containers of no compose project did not stop: " + s.log.Words(err))
			left = append(left, shortIDs(loose)...)
		} else {
			stopped = append(stopped, shortIDs(loose)...)
		}
	}
	l.Result = activity.ResultOK
	if len(left) > 0 {
		l.Result = activity.ResultFailed
	}
	l.SetChanged(stopped)
	l.Down = left
	took()
	s.line(l)
}

// start starts again what the last stop recorded, group by group, the lowest priority first,
// each project's services by its compose order, waiting after each group but the last until
// none of what it started of the waited projects is starting, at most wait; then removes the
// record, at the bound too. With no record it does nothing; with Docker not answering it keeps
// the record for its next start; cut by a shutdown, it leaves it to that stop, which merges it.
func (s shutdownStep) start(ctx context.Context) {
	ids := s.readRecord()
	if len(ids) == 0 {
		return
	}
	if d := s.docker.info(); !dockerHere(d) {
		s.log.Info("nothing started again after the server's shutdown: Docker does not answer as this server's", setup.BootUnit+" tries again at Docker's next start")
		return
	}
	l := activityLine(activity.KindBoot, activity.PhaseEnd)
	took := s.took(&l)
	recorded, err := s.docker.containers(ids)
	if err != nil {
		s.log.Warn("nothing started again after the server's shutdown: " + s.log.Words(err))
		return
	}
	var down []shutdown.Container
	for _, c := range recorded {
		if !c.Running {
			down = append(down, c)
		}
	}
	groups, loose := shutdown.Plan(down, s.given)
	slices.Reverse(groups)
	bounded, cancel := context.WithTimeout(ctx, s.bound)
	defer cancel()
	started, left := s.each(bounded, groups, true, func(ctx context.Context, p shutdown.Project) error {
		return s.docker.run(ctx, append([]string{"compose", "-p", p.Name, "start"}, p.Services...)...)
	})
	if len(loose) > 0 {
		if err := s.docker.run(bounded, append([]string{"start"}, loose...)...); err != nil {
			s.log.Warn("containers of no compose project did not start: " + s.log.Words(err))
			left = append(left, shortIDs(loose)...)
		} else {
			started = append(started, shortIDs(loose)...)
		}
	}
	if ctx.Err() != nil {
		s.log.Info("the start was cut by a shutdown, whose stop keeps the record of what to start again")
		return
	}
	if err := os.Remove(s.record); err != nil && !errors.Is(err, os.ErrNotExist) {
		s.log.Warn("the record of the server's shutdown was not removed: " + s.log.Words(err))
	}
	l.Result = activity.ResultOK
	if len(left) > 0 {
		l.Result = activity.ResultFailed
	}
	l.SetChanged(started)
	l.Down = left
	took()
	s.line(l)
}

// each runs act on every project of groups, a group's at once, waiting for a group's waited
// projects before the next one (and, when starting, for what they started to leave
// starting, at most s.wait, after each group but the last); a project not waited for is
// waited for at the end, within ctx. It returns the projects act did and those it did not.
func (s shutdownStep) each(ctx context.Context, groups []shutdown.Group, starting bool, act func(context.Context, shutdown.Project) error) (done, left []string) {
	var mu sync.Mutex
	var unwaited sync.WaitGroup
	for i, g := range groups {
		var waited sync.WaitGroup
		for _, p := range g.Projects {
			wg := &waited
			if !p.Waited {
				wg = &unwaited
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				err := act(ctx, p)
				mu.Lock()
				defer mu.Unlock()
				if err != nil {
					s.log.Warn(p.Name + " did not start: " + s.log.Words(err))
					left = append(left, p.Name)
					return
				}
				done = append(done, p.Name)
			}()
		}
		waited.Wait()
		if starting && i < len(groups)-1 {
			s.settle(ctx, g)
		}
	}
	unwaited.Wait()
	return done, left
}

// settle waits until no container of g's waited projects is starting (its healthcheck not yet
// decided), at most s.wait: an unhealthy one ends the wait as a healthy one does, so one broken
// project never holds the others back for the whole wait.
func (s shutdownStep) settle(ctx context.Context, g shutdown.Group) {
	var names []string
	for _, p := range g.Projects {
		if p.Waited {
			names = append(names, p.Name)
		}
	}
	if len(names) == 0 {
		return
	}
	starting := func() (bool, error) {
		running, err := s.docker.containers(nil)
		if err != nil {
			return false, err
		}
		return !slices.ContainsFunc(running, func(c shutdown.Container) bool {
			return c.Health == "starting" && slices.Contains(names, c.Project())
		}), nil
	}
	w := boundedWait{what: strings.Join(names, ", ") + " to start", bound: min(s.wait, time.Until(deadlineOf(ctx))), every: s.every}
	if err := w.wait(ctx, s.log, starting); err != nil {
		s.log.Info("going on to the next priority: " + s.log.Words(err))
	}
}

// deadlineOf is ctx's deadline, far ahead without one.
func deadlineOf(ctx context.Context) time.Time {
	if d, ok := ctx.Deadline(); ok {
		return d
	}
	return time.Now().Add(24 * time.Hour)
}

// took returns what sets l's Took from now.
func (s shutdownStep) took(l *activity.Line) func() {
	start := time.Now()
	return func() {
		ms := time.Since(start).Milliseconds()
		l.Took = &ms
	}
}

// readRecord is the record's ids, none when it is missing or does not read.
func (s shutdownStep) readRecord() []string {
	data, err := os.ReadFile(s.record)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			s.log.Warn("the record of the server's shutdown did not read: " + s.log.Words(err))
		}
		return nil
	}
	return shutdown.ParseRecord(data)
}

// shortIDs are ids as Docker shows them, 12 characters.
func shortIDs(ids []string) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = id[:min(12, len(id))]
	}
	return out
}

// execDocker is shutdownDocker through the docker command.
type execDocker struct{}

func (execDocker) info() remote.DockerFacts { return dockerInfo() }

// containerFormat is what the step reads of a container in one inspect.
const containerFormat = `{"id":{{json .Id}},"restart":{{json .HostConfig.RestartPolicy.Name}},"running":{{json .State.Running}},"health":{{if .State.Health}}{{json .State.Health.Status}}{{else}}""{{end}},"labels":{{json .Config.Labels}}}`

func (execDocker) containers(ids []string) ([]shutdown.Container, error) {
	if ids == nil {
		out, err := exec.Command("docker", "ps", "-q", "--no-trunc").Output()
		if err != nil {
			return nil, dockerFailed("docker ps", err)
		}
		if ids = strings.Fields(string(out)); len(ids) == 0 {
			return nil, nil
		}
	}
	out, err := inspectAll("docker", ids, "inspect", "--type", "container", "--format", containerFormat)
	if err != nil {
		return nil, err
	}
	return parseShutdownContainers(out)
}

// parseShutdownContainers reads containerFormat's lines.
func parseShutdownContainers(out []byte) ([]shutdown.Container, error) {
	var cs []shutdown.Container
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		var v struct {
			ID      string            `json:"id"`
			Restart string            `json:"restart"`
			Running bool              `json:"running"`
			Health  string            `json:"health"`
			Labels  map[string]string `json:"labels"`
		}
		if err := json.Unmarshal([]byte(line), &v); err != nil {
			return nil, fmt.Errorf("docker inspect: %w", err)
		}
		if v.Labels == nil {
			v.Labels = map[string]string{}
		}
		cs = append(cs, shutdown.Container{ID: v.ID, Restart: v.Restart, Running: v.Running, Health: v.Health, Labels: v.Labels})
	}
	return cs, nil
}

func (execDocker) run(ctx context.Context, args ...string) error {
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Dir = "/"
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = shutdownGrace
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("docker %s: %w", strings.Join(args, " "), err)
	}
	return nil
}
