package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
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
	// given is the shutdown priority the server's admin gave a project user, nil for none;
	// projectUser whether the server's door names user, the only users a hold is made for
	// (userGate): a container's devopsy.door label is the project's to write.
	given       func(user string) *int
	projectUser func(user string) bool
	log         *report.Logger
	line        func(activity.Line)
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
	given, projectUser := doorEntries()
	s := shutdownStep{
		docker: execDocker{}, record: setup.ShutdownRecordPath(remote.UserConfigFile()), bootLink: h.path(setup.BootUnitLink),
		given: given, projectUser: projectUser, log: report.Default(), line: func(l activity.Line) { activityLog().Append(l) },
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

// doorEntries reads the project users' entries once: the priority each was given, and whether
// the door names a user. A config that does not read gives none a priority, said, so their
// projects stop at 0, not waited for, and names no user.
func doorEntries() (given func(user string) *int, projectUser func(user string) bool) {
	d, err := remote.ServerDoor()
	if err != nil {
		report.Default().Warn("the project users' entries did not read: "+report.Default().Words(err), "their projects have priority 0")
	}
	if err != nil || d == nil {
		return func(string) *int { return nil }, func(string) bool { return false }
	}
	return func(user string) *int { return d.Users[user].ShutdownPriority }, func(user string) bool { _, ok := d.Users[user]; return ok }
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
	marked, err := closeForStop(s.gate, s.bootLink)
	gated := err == nil
	if err != nil {
		s.log.Warn("the shutdown's hold on new changes was not put on: "+s.log.Words(err), "a release or another change may begin before "+setup.BootUnit+" has started the deploy user's projects")
	}
	var bases map[string]string
	var basesErr error
	if s.bases != nil {
		if bases, basesErr = s.bases(); basesErr != nil {
			details := []string{"the shutdown does not wait for a release or another change under way in an environment it did not read"}
			if gated && !marked {
				// The gate then stays unmarked.
				details = append(details, "after the boot, a project of the deploy user's where an operation was cut stays down", "--status of that environment says how to settle the cut")
			}
			s.log.Warn("not all of the deploy user's environments were read: "+s.log.Words(basesErr), details...)
		}
	}
	release, busy := s.holdOwn(ctx, bases)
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
	// What an earlier start kept down, in an environment an operation was cut in since (a sync
	// into it, begun once that start opened the gate), is left to the cut's settling: the start
	// after the boot would start it by id, a database on half a copy. Read under the locks held.
	earlier = s.settledEarlier(earlier, bases, busy, marked)
	running = without(running, busy)
	recorded := shutdown.Record(slices.Clone(running), earlier)
	if err := s.writeRecord(recorded); err != nil {
		refuse("the shutdown's record was not written: " + s.log.Words(err))
		return
	}
	// The record is now the shutdown's own, every operation ended or left running: the start
	// may take a cut there for one from before the shutdown. Not where an environment was not
	// read, an operation there not waited for.
	if gated && basesErr == nil {
		if err := markGate(s.gate); err != nil {
			s.log.Warn("the shutdown's record was not marked as this shutdown's: "+s.log.Words(err), "a project where an operation was cut stays down after the boot")
		}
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
	// A busy environment's projects are left running (holdOwn), out of the plan as of the record,
	// with the containers devopsy runs for the change under way there.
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
// With no record it does nothing, and an empty one it removes; with Docker not answering, its
// record's containers not read, or cut (a shutdown, Docker's stop), it keeps the record whole,
// for the next start of Docker or that shutdown's stop, which merges it. Each run that found a
// record writes its line.
// The shutdown's gate holds every change off while it starts: one found open (a start with no
// shutdown before it) it closes. Each project user with a project to start gets a hold of its
// own (userGate), opened once that user's projects ended; the gate opens once the deploy user's
// projects and the loose containers started, or as it ends, but where it keeps the record whole,
// every hold then kept. A lock found held under them is a short hold (a --status, a setup until
// Docker's restart is confirmed, a script letting go at the gate), waited for within the group's
// wait. Where an operation was cut (envCut), a compose start would start what that operation
// stopped, as a dependency: under a gate its stop marked (gateMarked), the record its own, a
// deploy user's project there starts container by container, the cut being from before the
// shutdown, which waited for what ran; a project user's, whose operations the stop did not wait
// for, and any project there under a gate not so marked (a record left, an operation since on
// what it holds), stays down and leaves the record, to the cut's own settling. One whose lock is
// still held after that wait, or whose cut was not read, stays down and in the record.
func (s shutdownStep) start(ctx context.Context) {
	trusted := gateMarked(s.gate)
	keepGate, opened := false, false
	open := func() {
		if opened {
			return
		}
		opened = true
		if err := openGate(s.gate); err != nil {
			holdNotEnded(s.log, "", err)
		}
	}
	defer func() {
		if keepGate {
			return
		}
		open()
		for _, u := range userGates(s.gate) {
			s.openUserGate(u)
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
	// cutShort says the cut, naming the projects whose start it cut (cutting).
	cutShort := func(cutting []string) {
		keepGate = true
		details := []string{setup.BootUnit + " tries again at Docker's next start: the shutdown's record stays whole"}
		if len(cutting) > 0 {
			details = append([]string{"it was starting " + strings.Join(cutting, ", ")}, details...)
		}
		s.log.Info("the start after the server's shutdown was cut", details...)
		end(activity.ResultCut)
	}
	bounded, cancel := context.WithTimeout(ctx, s.bound)
	defer cancel()
	if d := s.docker.info(bounded); !dockerHere(d) {
		keepGate = true
		s.log.Info("nothing started again after the server's shutdown: Docker does not answer as this server's", setup.BootUnit+" tries again at Docker's next start")
		end(activity.ResultRefused)
		return
	}
	// One found open (no shutdown before it) is closed; one found closed and unmarked (--reboot's,
	// a stop that refused) becomes this start's own, so no --reboot opens it under the start.
	closedHere := !gateClosed(s.gate)
	if !trusted {
		if err := closeGate(s.gate); err != nil {
			s.log.Warn("the shutdown's hold on new changes was not put on: "+s.log.Words(err), "a release or another change may begin while "+setup.BootUnit+" starts the projects")
		}
	}
	recorded, err := s.docker.containers(bounded, ids)
	if err != nil {
		if ctx.Err() != nil {
			cutShort(nil)
			return
		}
		// A gate this start closed held nothing before it: open again as it ends.
		keepGate = !closedHere
		kept, fix := "the shutdown's record is kept as it was", startAgainFix()
		if keepGate {
			kept, fix = kept+", and the shutdown's hold on new changes stays on", shutdownSetupFix()
		}
		s.log.Say(report.WarnLevel, "nothing started again after the server's shutdown: "+s.log.Words(err), []string{kept}, fix)
		end(activity.ResultFailed)
		return
	}
	groups, loose := shutdown.Plan(recorded, s.given, func(c shutdown.Container) bool { return !c.Running })
	slices.Reverse(groups)
	// Each project user's own hold, closed before the gate opens; a cut keeps it.
	var holdMu sync.Mutex
	starting := map[string]int{}
	for _, g := range groups {
		for _, p := range g.Projects {
			if p.User != "" && s.projectUser != nil && s.projectUser(p.User) {
				starting[p.User]++
			}
		}
	}
	// A hold a cut start left, for a user with nothing to start now, is opened: the gate holds
	// that user until it opens.
	for _, u := range userGates(s.gate) {
		if starting[u] == 0 {
			s.openUserGate(u)
		}
	}
	for _, u := range slices.Sorted(maps.Keys(starting)) {
		if err := closeGate(userGate(s.gate, u)); err != nil {
			s.log.Warn("the shutdown's hold on new changes was not put on for "+u+": "+s.log.Words(err), "a release or another change may begin in "+u+"'s projects while "+setup.BootUnit+" starts them")
		}
	}
	userDone := func(user string) {
		if ctx.Err() != nil {
			return
		}
		holdMu.Lock()
		defer holdMu.Unlock()
		if starting[user] == 0 {
			// No hold of its own: none at all (the deploy user's), or not the door's.
			return
		}
		if starting[user]--; starting[user] == 0 {
			s.openUserGate(user)
		}
	}
	var bases map[string]string
	var basesErr error
	if s.bases != nil {
		bases, basesErr = s.bases()
	}
	settle := "--status of that environment says how to settle the cut"
	r := s.each(bounded, groups, "start", nil, func(ctx context.Context, p shutdown.Project) error {
		defer userDone(p.User)
		// The group's projects begin at once: its wait's end.
		deadline := time.Now().Add(s.wait)
		ids, services := p.IDs, p.Services
		read := func() (string, error) {
			switch base := bases[p.Name]; {
			case p.User != "" && s.cutAs != nil:
				return s.cutAs(ctx, p.User, p.Name)
			case p.User != "":
			case base != "":
				return envCut(base)
			case basesErr != nil:
				// Not found among environments not all read: whether it is one is not known.
				return "", basesErr
			}
			return "", nil
		}
		cut, err := read()
		if bound := time.Until(deadline); err == nil && cut == cutBusy && bound > 0 {
			w := boundedWait{what: "the command under way in " + p.Name, bound: bound, every: s.every}
			_ = w.wait(ctx, s.log, func() (bool, error) {
				cut, err = read()
				return err != nil || cut != cutBusy, nil
			})
		}
		switch {
		case err != nil:
			return keptDown(ids, "whether an operation was cut there could not be read", s.log.Words(err))
		case cut == cutBusy:
			// What an operation under way wrote reads as a cut: kept for a start after it.
			return keptDown(ids, "a release or another change is under way there")
		case cut != "" && (p.User != "" || !trusted):
			// Left to the cut's own settling, out of the record.
			return stillDown{nil, &report.Failure{Msg: cutKindWords(cut), Details: []string{settle}}}
		case cut != "":
			if err := s.docker.run(ctx, append([]string{"start"}, ids...)...); err != nil {
				return stillDown{ids, err}
			}
			s.log.Info(p.Name+": started container by container", cutKindWords(cut)+": compose would also have started the services that operation left stopped", settle)
			return nil
		}
		err = s.docker.run(ctx, append([]string{"compose", "-p", p.Name, "start", "--"}, services...)...)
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
	// After a cut, as after a group's, nothing begins, and the start the cut ended goes unsaid.
	if len(loose) > 0 && ctx.Err() == nil {
		if err := s.docker.run(bounded, append([]string{"start"}, loose...)...); err != nil {
			if ctx.Err() == nil {
				s.log.Warn("containers of no compose project did not start: " + s.log.Words(err))
			}
			r.failed(loose, shortIDs(loose)...)
		} else {
			r.did(shortIDs(loose)...)
		}
	}
	// The gate opens once the deploy user's projects and the loose containers started: a
	// project user's start still under way holds off that user's changes alone, by its own hold.
	r.own.Wait()
	if ctx.Err() == nil {
		open()
	}
	started, left, kept := r.wait()
	l.SetChanged(started)
	l.SetDown(left)
	if ctx.Err() != nil {
		cutShort(left)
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

// openUserGate opens user's own hold, saying a failure.
func (s shutdownStep) openUserGate(user string) {
	if err := openGate(userGate(s.gate, user)); err != nil {
		holdNotEnded(s.log, user, err)
	}
}

// keptDown is a project the start leaves down, why in msg and details, and in the record, for
// the next start: nothing known says it is safe to start now.
func keptDown(ids []string, msg string, details ...string) stillDown {
	return stillDown{ids, &report.Failure{Msg: msg, Details: append(details, "it stays in the shutdown's record, and the next start tries it again")}}
}

// settledEarlier is earlier, an earlier record's containers, but those down in a deploy user's
// environment (bases) where a change is under way (busy), an operation was cut, or whose cut was
// not read, each said: they were down at the stop, kept by a start that opened the gate, and an
// operation run since on that environment left it as only its settling may start. Under a gate
// marked since that record (held), no operation ran since, and a cut is read for none. Read
// under the stop's locks.
func (s shutdownStep) settledEarlier(earlier []shutdown.Container, bases map[string]string, busy []string, held bool) []shutdown.Container {
	gone := map[string][]string{}
	for _, c := range earlier {
		name := c.Project()
		if c.Running || c.User() != "" {
			continue
		}
		if _, read := gone[name]; read {
			continue
		}
		base := bases[name]
		var cut string
		var err error
		if !held && base != "" && !slices.Contains(busy, name) {
			cut, err = cutKind(base)
		}
		switch {
		case slices.Contains(busy, name):
			gone[name] = []string{"a release or another change is under way there", "they stay down after the boot",
				"--status of that environment says whether that change was cut, and how to settle the cut"}
		case err != nil:
			gone[name] = []string{"whether an operation was cut there could not be read", s.log.Words(err), "they stay down after the boot",
				"--status of that environment says whether an operation was cut, and how to settle the cut"}
		case cut != "":
			gone[name] = []string{cutKindWords(cut), "they stay down after the boot until the cut is settled", "--status of that environment says how to settle the cut"}
		default:
			gone[name] = nil
		}
	}
	for _, name := range slices.Sorted(maps.Keys(gone)) {
		if why := gone[name]; why != nil {
			s.log.Warn(name+": containers an earlier start left down are out of the shutdown's record: "+why[0], why[1:]...)
		}
	}
	return slices.DeleteFunc(earlier, func(c shutdown.Container) bool { return !c.Running && c.User() == "" && gone[c.Project()] != nil })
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
	// own counts the deploy user's projects, the start's gate opening once they ended.
	own sync.WaitGroup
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
// together, s.waitBudget. before, when set, runs before each group begins. A start ctx cut
// begins no group after, and a project's start the cut ended is left unsaid, for the cut's own
// line to name: it was cut, not refused.
func (s shutdownStep) each(ctx context.Context, groups []shutdown.Group, verb string, before func(context.Context), act func(context.Context, shutdown.Project) error) *progress {
	r := &progress{}
	budget := newSharedBound(s.waitBudget())
	for i, g := range groups {
		if verb == "start" && ctx.Err() != nil {
			break
		}
		var waited sync.WaitGroup
		if before != nil && i > 0 {
			before(ctx)
		}
		group := newSharedBound(s.wait)
		for _, p := range g.Projects {
			r.all.Add(1)
			if p.User == "" {
				r.own.Add(1)
			}
			if p.Waited {
				waited.Add(1)
			}
			go func() {
				defer r.all.Done()
				if p.User == "" {
					defer r.own.Done()
				}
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
					if verb == "start" && ctx.Err() != nil {
						r.failed(ids, p.Name)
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
	// A cut goes on to nothing: the start's own line says it.
	if err := w.wait(ctx, s.log, settled); err != nil && ctx.Err() == nil {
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
	// Its stdout is what it acted on (docker start's and stop's ids), nothing the journal needs;
	// its stderr is compose's and Docker's own words.
	cmd.Stdout, cmd.Stderr = io.Discard, os.Stderr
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
