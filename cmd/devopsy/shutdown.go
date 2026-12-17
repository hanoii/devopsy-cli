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
	info(ctx context.Context) remote.DockerFacts
	// containers reads ids, the running ones when ids is nil; an id gone is none.
	containers(ctx context.Context, ids []string) ([]shutdown.Container, error)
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
	// bound is the run's, wait the start's per group, every how often it looks, lockWait the
	// stop's for the operations under way.
	bound, wait, every, lockWait time.Duration
	// gate is the shutdown's gate (setup.ShutdownGate).
	gate string
	// bases are the deploy user's environments' directories by compose name (ownBases); nil
	// for none.
	bases func() (map[string]string, error)
	// cutAs reads, as a project user, what a cut left in its environment of a compose name
	// (doorCuts.cut).
	cutAs func(ctx context.Context, user, name string) (string, error)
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
		bound: shutdownStopBound, wait: shutdownGroupWait, every: time.Second, lockWait: shutdownLockWait,
		gate: h.path(setup.ShutdownGate), bases: ownBases, cutAs: (&doorCuts{}).cut,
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
		report.Default().Warn("the project users' entries did not read: "+report.Default().Words(err), "their projects have priority 0")
		return func(string) *int { return nil }
	}
	if d == nil {
		return func(string) *int { return nil }
	}
	return func(user string) *int { return d.Users[user].ShutdownPriority }
}

// stop stops the projects running, group by group, the highest priority first, each project by
// its compose order, after recording what it will stop: a record that does not write stops
// nothing, and none is written with nothing to keep. Before it reads anything it closes the
// shutdown's gate, then waits for the operations under way in the deploy user's environments
// (holdOwn), holding their locks to its end: one still under way then owns its environment,
// left out of the record. It stops nothing where no start would
// follow it (the boot unit not enabled) or Docker is not this host's or does not answer.
func (s shutdownStep) stop(ctx context.Context) {
	l := activityLine(activity.KindShutdown, activity.PhaseEnd)
	took := s.took(&l)
	refuse := func(why string) {
		s.log.Warn("nothing stopped for the server's shutdown: " + why)
		l.Result = activity.ResultRefused
		took()
		s.line(l)
	}
	if _, err := os.Stat(s.bootLink); err != nil {
		refuse(setup.BootUnit + " is not enabled, so nothing would start the containers again")
		return
	}
	ctx, cancel := context.WithTimeout(ctx, s.bound)
	defer cancel()
	if d := s.docker.info(ctx); !dockerHere(d) {
		refuse("Docker does not answer as this server's")
		return
	}
	// The gate first: nothing begins from here to the start after the boot. A gate that does
	// not close keeps nothing from stopping.
	if err := closeGate(s.gate); err != nil {
		s.log.Warn("the shutdown's hold on new changes did not begin: "+s.log.Words(err), "a release or another change may begin before "+setup.BootUnit+" ends")
	}
	release, busy := s.holdOwn(ctx)
	defer release()
	running, err := s.docker.containers(ctx, nil)
	if err != nil {
		refuse(s.log.Words(err))
		return
	}
	var earlier []shutdown.Container
	if ids, _ := s.readRecord(); len(ids) > 0 {
		if earlier, err = s.docker.containers(ctx, ids); err != nil {
			refuse("the shutdown's record did not read: " + s.log.Words(err))
			return
		}
	}
	recorded := shutdown.Record(without(slices.Clone(running), busy), without(earlier, busy))
	if err := s.writeRecord(recorded); err != nil {
		refuse("the shutdown's record was not written: " + s.log.Words(err))
		return
	}
	// Before each group, what started since the last read joins the record: a release's up
	// recreating a container, which the group's own stop would then stop by hand.
	since := func(ctx context.Context) {
		now, err := s.docker.containers(ctx, nil)
		if err != nil {
			return
		}
		more := false
		for _, id := range shutdown.Record(without(now, busy), nil) {
			if !slices.Contains(recorded, id) {
				recorded, more = append(recorded, id), true
			}
		}
		if more {
			if err := s.writeRecord(recorded); err != nil {
				s.log.Warn("the shutdown's record was not updated: "+s.log.Words(err), "a container that started since it was written stops, and does not start again")
			}
		}
	}
	groups, loose := shutdown.Plan(running, s.given, func(shutdown.Container) bool { return true })
	r := s.each(ctx, groups, "stop", since, func(ctx context.Context, p shutdown.Project) error {
		return s.docker.run(ctx, "compose", "-p", p.Name, "stop")
	})
	if len(loose) > 0 {
		if err := s.docker.run(ctx, append([]string{"stop"}, loose...)...); err != nil {
			s.log.Warn("containers of no compose project did not stop: " + s.log.Words(err))
			r.failed(nil, shortIDs(loose)...)
		} else {
			r.did(shortIDs(loose)...)
		}
	}
	stopped, left, _ := r.wait()
	l.Result = activity.ResultOK
	if len(left) > 0 {
		l.Result = activity.ResultFailed
	}
	l.SetChanged(stopped)
	l.SetDown(left)
	took()
	s.line(l)
}

// start starts again what the last stop recorded, group by group, the lowest priority first,
// each project's down services by its compose order, going on to the next group once the
// group's starts ended and none of what they started is starting, or at most s.wait after the
// group began, the waits together never past what leaves the last groups a try (waitBudget),
// a start still under way then waited for at the end. A project compose refuses to start is
// started container by container, as Docker's policy would have. The record then keeps what
// the step did not start (a start that failed, or one its bound or a cut never reached) and
// goes when that is nothing: what it started is Docker's policy's again, whatever it does next.
// With no record it does nothing, and an empty one it removes; with Docker not answering, or
// cut (a shutdown, Docker's stop), it keeps the record whole, for the next start of Docker or
// that shutdown's stop, which merges it. Each run that found a record writes its line.
// It opens the shutdown's gate as it ends, but where it keeps the record whole: until then no
// operation begins, so it takes no lock. Where an operation was cut (cutKind), a compose start
// would start what that operation stopped, as a dependency: at the start after a shutdown (the
// gate closed), a deploy user's project there starts container by container, the cut being from
// before the shutdown, which waited for what ran; a project user's, whose operations the stop
// did not wait for, and any project there at a later start (a record left, the gate open, an
// operation since on what the record holds), stays down and leaves the record, to the cut's own
// settling.
func (s shutdownStep) start(ctx context.Context) {
	closed := gateClosed(s.gate)
	keepGate := false
	defer func() {
		if keepGate {
			return
		}
		if err := openGate(s.gate); err != nil {
			holdNotEnded(s.log, err)
		}
	}()
	ids, there := s.readRecord()
	if !there {
		return
	}
	if len(ids) == 0 {
		s.removeRecord()
		return
	}
	l := activityLine(activity.KindBoot, activity.PhaseEnd)
	took := s.took(&l)
	end := func(result string) {
		l.Result = result
		took()
		s.line(l)
	}
	bounded, cancel := context.WithTimeout(ctx, s.bound)
	defer cancel()
	if d := s.docker.info(bounded); !dockerHere(d) {
		keepGate = true
		s.log.Info("nothing started again after the server's shutdown: Docker does not answer as this server's", setup.BootUnit+" tries again at Docker's next start")
		end(activity.ResultRefused)
		return
	}
	recorded, err := s.docker.containers(bounded, ids)
	if err != nil {
		s.log.Warn("nothing started again after the server's shutdown: " + s.log.Words(err))
		end(activity.ResultFailed)
		return
	}
	groups, loose := shutdown.Plan(recorded, s.given, func(c shutdown.Container) bool { return !c.Running })
	slices.Reverse(groups)
	var bases map[string]string
	if s.bases != nil {
		if bases, err = s.bases(); err != nil {
			s.log.Warn("the deploy user's environments were not all read: "+s.log.Words(err), "a project whose environment was not read starts as if no operation was cut there")
		}
	}
	settle := "--status of that environment says how to settle the cut"
	r := s.each(bounded, groups, "start", nil, func(ctx context.Context, p shutdown.Project) error {
		ids, services := p.IDs, p.Services
		cut := ""
		if p.User == "" {
			if base := bases[p.Name]; base != "" {
				cut = cutKind(base)
			}
		} else if s.cutAs != nil {
			kind, err := s.cutAs(ctx, p.User, p.Name)
			if err != nil {
				// Nothing known of a cut there: kept down, and in the record, for a later start.
				return stillDown{ids, &report.Failure{Msg: "whether an operation was cut there could not be read",
					Details: []string{s.log.Words(err), "it stays in the shutdown's record, and the next start tries it again"}}}
			}
			cut = kind
		}
		switch {
		case cut != "" && (p.User != "" || !closed):
			// Left to the cut's own settling, out of the record.
			return stillDown{nil, &report.Failure{Msg: cutKindWords(cut), Details: []string{settle}}}
		case cut != "":
			if err := s.docker.run(ctx, append([]string{"start"}, ids...)...); err != nil {
				return stillDown{ids, err}
			}
			s.log.Info(p.Name+": started container by container", cutKindWords(cut)+": compose would also have started the services it left stopped", settle)
			return nil
		}
		err := s.docker.run(ctx, append([]string{"compose", "-p", p.Name, "start", "--"}, services...)...)
		if err != nil && ctx.Err() == nil {
			// Compose refuses a project whose dependency fails its healthcheck, and leaves the
			// rest down: its containers started one by one, as Docker's policy would have.
			if again := s.docker.run(ctx, append([]string{"start"}, ids...)...); again == nil {
				s.log.Info(p.Name+": started container by container", "compose did not start it: "+s.log.Words(err))
				return nil
			}
		}
		return stillDown{ids, err}
	})
	if len(loose) > 0 {
		if err := s.docker.run(bounded, append([]string{"start"}, loose...)...); err != nil {
			s.log.Warn("containers of no compose project did not start: " + s.log.Words(err))
			r.failed(loose, shortIDs(loose)...)
		} else {
			r.did(shortIDs(loose)...)
		}
	}
	started, left, kept := r.wait()
	l.SetChanged(started)
	l.SetDown(left)
	if ctx.Err() != nil {
		keepGate = true
		s.log.Info("the start after the server's shutdown was cut", "the shutdown's record stays whole, and "+setup.BootUnit+" tries again at Docker's next start")
		end(activity.ResultCut)
		return
	}
	if err := s.writeRecord(kept); err != nil {
		s.log.Warn("the shutdown's record was not updated to what is still down: " + s.log.Words(err))
	} else if len(kept) > 0 {
		s.log.Warn("containers still down after the server's shutdown: "+strings.Join(shortIDs(kept), ", "),
			"the shutdown's record keeps them, and the next start of Docker, or --server-setup, tries to start them again")
	}
	if len(left) > 0 {
		end(activity.ResultFailed)
		return
	}
	end(activity.ResultOK)
}

// stillDown is a start's failure err (nil for none) with the ids it left down.
type stillDown struct {
	ids []string
	err error
}

func (d stillDown) Error() string {
	if d.err == nil {
		return ""
	}
	return d.err.Error()
}
func (d stillDown) Unwrap() error { return d.err }

// waitBudget is how long a start's waits between groups may take together: its bound but two
// groups' waits, so the last groups (the proxy, a tunnel) always get a try.
func (s shutdownStep) waitBudget() time.Duration { return max(s.bound-2*s.wait, s.wait) }

// progress is what each did and did not, filled in as its projects end: names for the line,
// and the ids of what it did not (kept, a start's record).
type progress struct {
	mu               sync.Mutex
	done, left, kept []string
	all              sync.WaitGroup
}

func (r *progress) did(names ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.done = append(r.done, names...)
}

func (r *progress) failed(ids []string, names ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.left = append(r.left, names...)
	r.kept = append(r.kept, ids...)
}

// wait waits for every project each began, then gives what was done and what was not, by name,
// and the ids of what was not.
func (r *progress) wait() (done, left, kept []string) {
	r.all.Wait()
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.done), slices.Clone(r.left), slices.Clone(r.kept)
}

// each runs act (the verb its failure says) on every project of groups, a group's at once, and
// returns before the projects not waited for end, for its caller to act on the loose
// containers first, then wait (progress.wait). A stop waits for a group's waited projects
// before the next group; a start, until they ended and, after each group but the last, none of
// what they started is starting, at most s.wait from the group's beginning and, all its waits
// together, s.waitBudget. before, when set, runs before each group begins.
func (s shutdownStep) each(ctx context.Context, groups []shutdown.Group, verb string, before func(context.Context), act func(context.Context, shutdown.Project) error) *progress {
	r := &progress{}
	budget := newSharedBound(s.waitBudget())
	for i, g := range groups {
		var waited sync.WaitGroup
		if before != nil && i > 0 {
			before(ctx)
		}
		group := newSharedBound(s.wait)
		for _, p := range g.Projects {
			r.all.Add(1)
			if p.Waited {
				waited.Add(1)
			}
			go func() {
				defer r.all.Done()
				if p.Waited {
					defer waited.Done()
				}
				if err := act(ctx, p); err != nil {
					ids := p.IDs
					var d stillDown
					if errors.As(err, &d) {
						ids, err = d.ids, d.err
					}
					if err == nil {
						r.did(p.Name)
						return
					}
					s.log.SayErr(report.WarnLevel, report.Wrapf(nil, "%s did not %s: %w", p.Name, verb, err))
					r.failed(ids, p.Name)
					return
				}
				r.did(p.Name)
			}()
		}
		if verb == "start" {
			// With the waits' budget spent, the next group begins at once, saying nothing.
			if time.Until(budget.deadline) > 0 {
				s.settle(ctx, g, &waited, group.within(budget.within(0)), i < len(groups)-1)
			}
		} else {
			waited.Wait()
		}
	}
	return r
}

// settle waits until g's waited projects' starts ended and, with health, no container of
// theirs is starting (its healthcheck not yet decided), at most bound: an unhealthy one ends
// the wait as a healthy one does, and a start compose holds on a dependency's health goes on
// past it, so one broken project never holds the others back for longer.
func (s shutdownStep) settle(ctx context.Context, g shutdown.Group, waited *sync.WaitGroup, bound time.Duration, health bool) {
	var names []string
	for _, p := range g.Projects {
		if p.Waited {
			names = append(names, p.Name)
		}
	}
	if len(names) == 0 {
		return
	}
	ended := make(chan struct{})
	go func() { waited.Wait(); close(ended) }()
	settled := func() (bool, error) {
		select {
		case <-ended:
		default:
			return false, nil
		}
		if !health {
			return true, nil
		}
		running, err := s.docker.containers(ctx, nil)
		if err != nil {
			return false, err
		}
		return !slices.ContainsFunc(running, func(c shutdown.Container) bool {
			return c.Health == "starting" && slices.Contains(names, c.Project())
		}), nil
	}
	w := boundedWait{what: "the start of " + strings.Join(names, ", "), bound: bound, every: s.every}
	if err := w.wait(ctx, s.log, settled); err != nil {
		next := "going on to the next priority: "
		if !health {
			next = "going on without waiting longer: "
		}
		s.log.Info(next + s.log.Words(err))
	}
}

// took returns what sets l's Took from now.
func (s shutdownStep) took(l *activity.Line) func() {
	start := time.Now()
	return func() {
		ms := time.Since(start).Milliseconds()
		l.Took = &ms
	}
}

// readRecord is the record's ids, there whether its file is (it may hold none); a file that
// does not read is said, and is none.
func (s shutdownStep) readRecord() (ids []string, there bool) {
	data, err := os.ReadFile(s.record)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			s.log.Warn("the shutdown's record did not read: " + s.log.Words(err))
		}
		return nil, false
	}
	return shutdown.ParseRecord(data), true
}

// writeRecord makes the record ids, or removes it for none: an empty record would read as one
// no start took (W0017).
func (s shutdownStep) writeRecord(ids []string) error {
	if len(ids) == 0 {
		if err := os.Remove(s.record); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	return setup.WriteFile(s.record, shutdown.RecordText(ids), 0o600)
}

// removeRecord removes the record, saying a failure.
func (s shutdownStep) removeRecord() {
	if err := s.writeRecord(nil); err != nil {
		s.log.Warn("the shutdown's record was not removed: " + s.log.Words(err))
	}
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

func (execDocker) info(ctx context.Context) remote.DockerFacts { return dockerInfoWith(ctx, "docker") }

// containerFormat is what the step reads of a container in one inspect.
// The id is .ID: an inspect's format runs against Docker's typed object, where .Id is no field,
// and the CLI then runs it against the raw JSON, where a container with no healthcheck has no
// State.Health and the format fails.
const containerFormat = `{"id":{{json .ID}},"restart":{{json .HostConfig.RestartPolicy.Name}},"running":{{json .State.Running}},"health":{{if .State.Health}}{{json .State.Health.Status}}{{else}}""{{end}},"labels":{{json .Config.Labels}}}`

func (execDocker) containers(ctx context.Context, ids []string) ([]shutdown.Container, error) {
	if ids == nil {
		out, err := exec.CommandContext(ctx, "docker", "ps", "-q", "--no-trunc").Output()
		if err != nil {
			return nil, dockerFailed("docker ps", err)
		}
		if ids = strings.Fields(string(out)); len(ids) == 0 {
			return nil, nil
		}
	}
	out, err := inspectAllWith(ctx, "docker", ids, "inspect", "--type", "container", "--format", containerFormat)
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
	// Its own group, ended whole: compose runs as a plugin, a child of the docker client.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		go ending{group: true, grace: shutdownGrace}.end([]int{cmd.Process.Pid})
		return nil
	}
	cmd.WaitDelay = shutdownGrace + time.Second
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("docker %s: %w", strings.Join(args, " "), err)
	}
	return nil
}
