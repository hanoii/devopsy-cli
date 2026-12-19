package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/images"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// upFor brings name up (up -d --wait) for an import and returns what puts
// it back as it was: stopped again when it was not running before (a
// service down before stays down). keep leaves it up whatever it was (a
// child's first release); noDeps starts none of its dependencies (a
// sync's: one it stopped stays down through the imports).
func upFor(ctx context.Context, cwd, name string, keep, noDeps bool) (down func() error, was string, err error) {
	down = func() error { return nil }
	states, err := serviceStates(cwd)
	if err != nil {
		return down, "", err
	}
	was = states[name]
	up := []string{"up", "-d", "--wait", name}
	if noDeps {
		up = []string{"up", "-d", "--wait", "--no-deps", name}
	}
	if states[name] != "running" && !keep {
		down = func() error {
			report.Info("stopping " + name + " again: it was down before")
			if err := compose(cwd, errOut, "stop", name); err != nil {
				return fmt.Errorf("docker compose stop: %w", err)
			}
			return nil
		}
	}
	// Said first: compose's lines that follow would read as the step
	// before's (a sync's export, on the parent).
	if states[name] == "running" {
		report.Info("waiting for " + name + " to be up, to import into it")
	} else {
		report.Info("starting " + name + " to import into it")
	}
	// An up that fails may have started it all the same (unhealthy, or
	// late): down then too.
	if err := composeContext(ctx, cwd, errOut, up...); err != nil {
		return down, was, fmt.Errorf("docker compose up %s: %w", name, err)
	}
	return down, was, nil
}

// compose runs docker compose args in the project at cwd, with its
// environment, to its end: in a process group of its own, so a
// terminal's Ctrl-C, which devopsy handles, never stops it halfway (a
// restore leaving a stopped app down without a word).
func compose(cwd string, stdout io.Writer, args ...string) error {
	return composeRun(context.Background(), cwd, stdout, true, args...)
}

// composeContext is compose, ended with ctx, in devopsy's process group.
func composeContext(ctx context.Context, cwd string, stdout io.Writer, args ...string) error {
	return composeRun(ctx, cwd, stdout, false, args...)
}

func composeRun(ctx context.Context, cwd string, stdout io.Writer, detach bool, args ...string) error {
	plan, err := cli.Build(cwd, append([]string{"--"}, args...), os.Environ())
	if err != nil {
		return err
	}
	if plan.StartsInRelease {
		if err := checkStartBinds(cwd); err != nil {
			return err
		}
	}
	// A start under the release lock too holds its start locks: a --destroy frees a claim
	// after its own release lock has gone with the environment's directory.
	if plan.StartsUIDs && !behindDoor() {
		locks, err := holdStartLocks(plan)
		if err != nil {
			return err
		}
		defer closeLocks(locks)
	}
	return runCompose(ctx, plan.Args, plan.Env, "", stdout, detach)
}

// composeDownProject takes the project at cwd down by its name alone, -p and no
// -f, whatever else args say: compose then finds by its own label what any
// release made, where with files it goes only by what they name. Its directory
// is none of the project's, whose .env compose would read. detach as in
// composeRun.
func composeDownProject(ctx context.Context, cwd string, stdout io.Writer, detach bool, args ...string) error {
	plan, err := cli.Build(cwd, []string{"--", "down"}, os.Environ())
	if err != nil {
		return err
	}
	name := envValue(plan.Env, "COMPOSE_PROJECT_NAME")
	if name == "" {
		return errors.New("no compose project name")
	}
	argv := append([]string{"docker", "compose", "-p", name, "down"}, args...)
	return runCompose(ctx, argv, plan.Env, "/", stdout, detach)
}

// envValue is key in env, a list of KEY=value, "" when unset.
func envValue(env []string, key string) string {
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, key+"="); ok {
			return v
		}
	}
	return ""
}

func runCompose(ctx context.Context, argv, env []string, dir string, stdout io.Writer, detach bool) error {
	trace(argv)
	cmd := exec.CommandContext(ctx, "docker", argv[1:]...)
	cmd.Env, cmd.Dir = dockerEnv("docker", env), dir
	cmd.Stdout, cmd.Stderr = stdout, errOut
	if composeLock != nil {
		// As fd 9 (ExtraFiles[i] is fd 3+i; nil ones are closed).
		cmd.ExtraFiles = []*os.File{nil, nil, nil, nil, nil, nil, composeLock}
	}
	if detach {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	}
	return cmd.Run()
}

// composeLock is the release lock (fd 9) once an import made it
// close-on-exec so its writer never holds it: composeRun gives it back
// to compose, which must hold it as in every other script.
var composeLock *os.File

// composeProfiles is COMPOSE_PROFILES as compose sees it in the project
// at cwd: the caller's, else the project's .env.
func composeProfiles(cwd string) string {
	plan, err := cli.Build(cwd, []string{"--", "ps"}, os.Environ())
	if err != nil {
		return ""
	}
	for _, kv := range plan.Env {
		if v, ok := strings.CutPrefix(kv, "COMPOSE_PROFILES="); ok {
			return v
		}
	}
	return ""
}

// composeServices lists the services docker compose ps prints for args.
// servicesIn are the services whose container is in one of states
// (serviceStates: one docker compose ps), sorted.
func servicesIn(cwd string, states ...string) ([]string, error) {
	all, err := serviceStates(cwd)
	if err != nil {
		return nil, err
	}
	var names []string
	for name, state := range all {
		if slices.Contains(states, state) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names, nil
}

// upServices are the services running or restarting: a container in a
// restart loop (a database on a datadir an aborted copy left half
// written) is up as far as a copy is concerned.
func upServices(cwd string) ([]string, error) {
	return servicesIn(cwd, "running", "restarting")
}

func intersect(a, b []string) []string {
	var out []string
	for _, s := range a {
		if slices.Contains(b, s) {
			out = append(out, s)
		}
	}
	return out
}

// startOpts are planStarts' choices.
type startOpts struct {
	// exited brings back only those of names whose container is stopped, exited or created
	// (made and never started, as an up whose start failed leaves it): one running, paused,
	// restarting or dead is left as it is, and bringBack judges it.
	exited bool
	// absent brings back, with exited, one with no container too, made anew: a failure past a
	// switch took it down, and devopsy stopping it says it ran.
	absent bool
	// recreate makes anew one whose container another image than the current release gives it
	// made (images.Recreate, another activation's, a hold): compose start would run the old
	// image on its data.
	recreate bool
	// written are services a copy wrote: with recreate, one running is made anew too when its
	// image changed, never left running on under the data the copy landed.
	written []string
	// make is for a record's make lines, services never made or made and never started: each of
	// names not running is made anew with its dependencies, as an up makes it, on the image the
	// current release gives it, a container left created or dead included (makeOpts). Stop lines
	// never take it: they are started as they are, none of their dependencies with them.
	make bool
	// all judges every one of names as up or down (bringBack), waiting on one that runs but is
	// not healthy yet: start-left's, whose names are what devopsy's own start left not up.
	// Without it, only what it brings back is judged: a service something else started (a run
	// step) is no longer one devopsy stopped, whatever its health.
	all bool
}

// makeOpts is the one way a make line is made, wherever it is (a settle, a finish go, the
// record's step after a run step).
var makeOpts = startOpts{make: true}

// starts are what devopsy brings back of what it stopped (planStarts): names, in their order,
// of which again are made anew (remake) and start started (started, startWaiting), and again
// the written services recreate makes anew though they run.
type starts struct {
	names, again, start []string
	make                bool
}

// planStarts is what of names, services devopsy stopped, comes back and how (startOpts): one
// place for every caller (a sync's, an import's, a restore's, a snapshot's, a settle's), each
// keeping its own words.
func planStarts(cwd string, names []string, o startOpts) (starts, error) {
	var s starts
	written := o.recreate && len(o.written) > 0
	if len(names) == 0 && !written {
		return s, nil
	}
	var states map[string]string
	if o.exited || o.make || written {
		var err error
		if states, err = serviceStates(cwd); err != nil {
			return s, err
		}
	}
	var gone []string
	for _, n := range names {
		if state, there := states[n]; o.make {
			if there && state == "running" {
				continue
			}
		} else if o.exited {
			switch {
			case !there && o.absent:
				gone = append(gone, n)
			case state != "exited" && state != "created":
				continue
			}
		}
		s.names = append(s.names, n)
	}
	// Nothing comes back: no image to compare.
	if len(s.names) == 0 && !written {
		return s, nil
	}
	// A make line is made by an up, which makes it on the current release's image itself.
	if o.make {
		s.make, s.again = true, slices.Clone(s.names)
		return s, nil
	}
	var changed []string
	if o.recreate {
		var err error
		if changed, err = images.Recreate(images.CLI{Door: behindDoor()}, composeName(cwd), remote.ReleaseFile(filepath.Join(cwd, cli.ProjectDirName), "")); err != nil {
			// Nothing comes back: started as they were, they could run an old image on the data.
			return starts{}, err
		}
	}
	s.again = intersect(s.names, changed)
	for _, n := range gone {
		if !slices.Contains(s.again, n) {
			s.again = append(s.again, n)
		}
	}
	if written {
		for _, n := range intersect(o.written, changed) {
			if states[n] == "running" && !slices.Contains(s.again, n) {
				s.again = append(s.again, n)
			}
		}
	}
	for _, n := range s.names {
		if !slices.Contains(s.again, n) {
			s.start = append(s.start, n)
		}
	}
	return s, nil
}

// remake makes s.again anew, each on the image its release gives it now, in one up -d
// --no-deps --wait, which waits until they run: none of their dependencies with them, but for
// make lines (s.make: up -d --wait).
func (s starts) remake(cwd string) error {
	if len(s.again) == 0 {
		return nil
	}
	up := []string{"up", "-d", "--no-deps", "--wait"}
	if s.make {
		up = []string{"up", "-d", "--wait"}
	}
	if err := compose(cwd, errOut, append(up, s.again...)...); err != nil {
		return fmt.Errorf("docker compose up: %w", err)
	}
	return nil
}

// started starts s.start in one compose start.
func (s starts) started(cwd string) error {
	if len(s.start) == 0 {
		return nil
	}
	if err := compose(cwd, errOut, append([]string{"start"}, s.start...)...); err != nil {
		return fmt.Errorf("docker compose start: %w", err)
	}
	return nil
}

// startWaiting is started, then a wait until they run and are healthy (waitHealthy).
func (s starts) startWaiting(cwd string) error {
	if err := s.started(cwd); err != nil || len(s.start) == 0 {
		return err
	}
	return waitHealthy(cwd, s.start)
}

// bringBack brings back names, services devopsy stopped or was to make (a record's stop and
// make lines, what an operation stopped itself), by the one reading of down every caller shares
// (a finish, a settle, a restore's, the record's step after a run step): planStarts picks what
// comes back and how, say tells it before anything is done (nil says nothing), what it starts or
// makes is waited for (waitHealthy, every one of it to its own end), and down is then what of it
// is not up, by one reading once every wait ended (downState), whatever the calls said: a
// service compose started that exits again, or runs unhealthy, is down. With o.all every one of
// names is judged so, one that runs but is not healthy yet waited for too. err is what failed on
// the way, or, with nothing failing, down by what each is (*notUpError).
func bringBack(cwd string, names []string, o startOpts, say func(starts)) (down []string, err error) {
	if len(names) == 0 && !(o.recreate && len(o.written) > 0) {
		return nil, nil
	}
	s, err := planStarts(cwd, names, o)
	if err != nil {
		// Nothing came back: all of names is as it was, down where it is not up.
		if down, derr := notUp(cwd, names); derr == nil {
			return down, err
		}
		return names, err
	}
	if !o.all && len(s.names) == 0 && len(s.again) == 0 {
		return nil, nil
	}
	if say != nil {
		say(s)
	}
	var errs []error
	if err := s.remake(cwd); err != nil {
		errs = append(errs, err)
	}
	if err := s.started(cwd); err != nil {
		errs = append(errs, err)
	}
	// What the wait timed out on stays so in the words below, unless it came up since.
	var waited *notUpError
	if len(errs) == 0 {
		// What it started, and what runs without being healthy yet (a run step's up a moment
		// ago): never what it left as it is (paused, dead), which no wait would see run.
		wait := slices.Clone(s.start)
		if entries, err := composeEntries(cwd, names...); err == nil && o.all {
			for _, n := range names {
				running := slices.ContainsFunc(entries, func(e psEntry) bool { return e.Service == n && e.State == "running" })
				if running && !up(entries, n) && !slices.Contains(wait, n) && !slices.Contains(s.again, n) {
					wait = append(wait, n)
				}
			}
		}
		if len(wait) > 0 {
			if err := waitHealthy(cwd, wait); err != nil && !errors.As(err, &waited) {
				errs = append(errs, err)
			}
		}
	}
	judged := s.names
	if o.all {
		judged = names
	}
	if len(judged) == 0 {
		return nil, errors.Join(errs...)
	}
	// Down is judged once every wait ended, all of judged by one reading (downState).
	entries, derr := composeEntries(cwd, judged...)
	if derr != nil {
		return judged, errors.Join(append(errs, derr)...)
	}
	left := &notUpError{state: map[string]string{}}
	for _, n := range judged {
		st := downState(entries, n)
		if st == "" {
			continue
		}
		if waited != nil && waited.state[n] == stateTimedOut && !settled(st) {
			st = stateTimedOut
		}
		left.names, left.state[n] = append(left.names, n), st
	}
	if len(errs) == 0 && len(left.names) > 0 {
		errs = append(errs, left)
	}
	return left.names, errors.Join(errs...)
}

// notUp is what of names is not up: with no container, or none of its containers running
// and, with a healthcheck, healthy (up, the one reading of up for everything devopsy brings
// back), where bringBack brought nothing back.
func notUp(cwd string, names []string) ([]string, error) {
	if len(names) == 0 {
		return nil, nil
	}
	// Read as waitHealthy reads them, by their names.
	entries, err := composeEntries(cwd, names...)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(slices.Clone(names), func(n string) bool { return up(entries, n) }), nil
}

// up is whether one of service's containers among entries runs and, with a healthcheck, is
// healthy (notUp).
func up(entries []psEntry, service string) bool {
	return slices.ContainsFunc(entries, func(e psEntry) bool {
		return e.Service == service && e.State == "running" && (e.Health == "" || e.Health == "healthy")
	})
}

// composeEntries are the project's containers, one-offs left out (serviceEntries).
func composeEntries(cwd string, services ...string) ([]psEntry, error) {
	var out bytes.Buffer
	if err := compose(cwd, &out, append([]string{"ps", "--all", "--format", "json"}, services...)...); err != nil {
		return nil, fmt.Errorf("docker compose ps: %w", err)
	}
	entries, err := serviceEntries(out.Bytes())
	if err != nil {
		return nil, fmt.Errorf("docker compose ps: %w", err)
	}
	return entries, nil
}

// stopServices stops what of a sync's side's set runs (cli.DataStops),
// in one docker compose stop, so Compose orders them by depends_on
// (dependents first), saying what and why, and records them first
// (syncState): restoreServices brings back only those. stopped is what
// it stopped (what of the set ran).
func stopServices(cwd string, set []cli.Stopped) (stopped []string, err error) {
	stop := cli.StoppedNames(set)
	if len(stop) == 0 {
		return nil, nil
	}
	// The record exists before anything can fail (startSyncState).
	rec, _ := readSyncRecord(cwd)
	if err := rec.write(cwd); err != nil {
		return nil, err
	}
	// The guard on the parent's side counts a restarting one as running:
	// stop it too.
	up, err := upServices(cwd)
	if err != nil {
		return nil, err
	}
	stop = intersect(stop, up)
	// What this sync stops, by its id: a sync that writes nothing starts
	// it again, and only it (restoreOwnStops).
	if id := os.Getenv(remote.SyncIDEnv); rec.ownID != id {
		rec.own, rec.ownID = nil, id
	}
	for _, name := range stop {
		if !slices.Contains(rec.stops, name) {
			rec.stops = append(rec.stops, name)
			rec.own = append(rec.own, name)
		}
	}
	if err := rec.write(cwd); err != nil {
		return nil, err
	}
	if len(stop) == 0 {
		return nil, nil
	}
	report.Info(cli.StoppingLine(set, stop))
	if err := compose(cwd, errOut, append([]string{"stop"}, stop...)...); err != nil {
		return stop, fmt.Errorf("docker compose stop: %w", err)
	}
	return stop, nil
}

// firstServices is what of services a child's first release gets made once its copy is in
// (restoreServices, a settle after a start that failed): those with data and the child side's
// set, in a profile that is up.
func firstServices(cwd string, services []cli.SyncService) []string {
	children := cli.StoppedNames(cli.DataStops(services, cli.SyncChild, ""))
	profiles := composeProfiles(cwd)
	var created []string
	for _, s := range services {
		if (s.Copies() || slices.Contains(children, s.Name)) && s.Active(profiles) {
			created = append(created, s.Name)
		}
	}
	return created
}

// makeServices makes names, only those the current release has (services), and returns what of
// them is still down (notUp), for its record: a first release's services at its finish go, with
// one up, waited for (compose creates what has no container, their dependencies with them), and
// the record's make lines (left), by a settle or the next finish go, brought back as everything
// devopsy brings back is (bringBack: made where they have no container, started where one was
// left created or exited), noted started again, left down by an earlier operation.
func makeServices(cwd string, services []cli.SyncService, names []string, left bool) (down []string, err error) {
	var have []string
	for _, s := range services {
		have = append(have, s.Name)
	}
	made := intersect(names, have)
	if left {
		return makeLeft(cwd, made, false)
	}
	if len(made) == 0 {
		return nil, nil
	}
	report.Info("creating " + report.Names(made).String())
	if err := compose(cwd, errOut, append([]string{"up", "-d", "--wait"}, made...)...); err != nil {
		// What it asked up and does not run is down; all of it when that does not read.
		if down, derr := notUp(cwd, made); derr == nil {
			return down, fmt.Errorf("docker compose up: %w", err)
		}
		return made, fmt.Errorf("docker compose up: %w", err)
	}
	return nil, nil
}

// healthyTimeout is how long restoreServices waits for a started service.
const healthyTimeout = 5 * time.Minute

// restoreOpts are restoreServices' choices.
type restoreOpts struct {
	// create makes a child's first release's services.
	create bool
	// recreate brings what was written back on its own image.
	recreate bool
	// fallback is what to start when there is no record.
	fallback []string
	// written are the services whose data the copy wrote.
	written []string
}

// restoreServices starts what a sync or an import stopped and waits
// until it runs and is healthy, whatever happened before: what the
// record holds (syncState), else o.fallback (a sync's side's set; nothing
// for an import, whose mark and record are written together). It reads
// the containers' state, so it also recovers after an interrupted sync.
// With o.create, a child's first release gets its data services and the
// child side's set created (finish go): never on an abort, which leaves
// it not live; the services an earlier finish go could not make (the
// record's make lines) are made then too, and those its own create could
// not make recorded so.
func restoreServices(cwd string, services []cli.SyncService, o restoreOpts) error {
	stop := o.fallback
	var errs []error
	// A child's first release had no containers: nothing was stopped,
	// and the finish hook expects the services up (an app to sanitize
	// through): those with data and the child side's set, by labels (an
	// unlabeled app following its own database, an import app without
	// data), the closure because up creates dependencies but never
	// dependents. Created with one up, as the run step's up would a
	// moment later, so not in a profile that is not up (an up naming one
	// starts it); only then: a service without a container in a
	// project that has others was removed on purpose. The record says so
	// (imports created some since); without one, no containers.
	rec, recorded := readSyncRecord(cwd)
	first := rec.first
	if !recorded {
		states, err := serviceStates(cwd)
		if err != nil {
			return err
		}
		first = len(states) == 0
	}
	if o.create && recorded {
		left := rec.make
		if len(left) > 0 {
			var err error
			if left, err = makeServices(cwd, services, left, true); err != nil {
				errs = append(errs, err)
			}
		}
		if first {
			// What is not up is recorded, made by whatever settles next.
			down, err := makeServices(cwd, services, firstServices(cwd, services), false)
			if err != nil {
				errs = append(errs, err)
			}
			for _, n := range down {
				if !slices.Contains(left, n) {
					left = append(left, n)
				}
			}
		}
		// The first line is done with once its create was asked, its make lines saying what
		// it could not make: no settle reads it, and a record left holding it alone would
		// outlive the sync.
		if now, _ := readSyncRecord(cwd); now.first || !slices.Equal(now.make, left) {
			now.first, now.make = false, left
			if err := now.save(cwd); err != nil {
				errs = append(errs, err)
			}
		}
	} else if first && o.create {
		if _, err := makeServices(cwd, services, firstServices(cwd, services), false); err != nil {
			errs = append(errs, err)
		}
	}
	// What a sync stopped comes back whatever its labels say now (an
	// inherited variable may have changed them since a cut one), if the
	// project still has it: compose start refuses a service it lacks.
	if recorded {
		var names []string
		for _, s := range services {
			names = append(names, s.Name)
		}
		stop = intersect(rec.stops, names)
	}
	// On a complete copy (recreate: a sync's finish go, a complete
	// import), a service whose image devopsy's compose file changed since
	// its container was made (another activation's container, a hold) is
	// made again, with no other: compose start would run the old image on
	// the new data, and one the copy's data landed under as it ran
	// (devopsy.data.stop never: written, what this copy wrote) would run on
	// with it, never one it did not touch (review: an import made a release
	// cut past its switch live on another service, without its run step).
	// Never otherwise: an abort in a release that syncs restores the
	// child's own data, which the release's images, not live, must not
	// touch (the release goes back).
	down, err := bringBack(cwd, stop, startOpts{exited: true, recreate: o.recreate, written: o.written}, func(s starts) {
		if len(s.again) > 0 {
			again := report.Names(s.again)
			report.Info("recreating " + again.String() + " on the " + again.Pick("image the release now gives it", "images the release now gives them"))
		}
		if len(s.start) > 0 {
			report.Info("starting " + report.Names(s.start).String())
		}
	})
	if err != nil {
		errs = append(errs, err)
	}
	if recorded {
		// What it brought back and is up goes from the record, and once nothing failed the
		// stop lines of services the project no longer has, which nothing can start; what is
		// still down stays (bringBack), and every other line (a take's, a writer's, the make
		// lines an abort or an import's restore makes none of), for whatever settles next.
		now, _ := readSyncRecord(cwd)
		started := func(name string) bool { return slices.Contains(rec.stops, name) }
		if len(errs) > 0 {
			started = func(name string) bool { return slices.Contains(stop, name) && !slices.Contains(down, name) }
		}
		now.stops, now.own = slices.DeleteFunc(now.stops, started), slices.DeleteFunc(now.own, started)
		if len(now.own) == 0 {
			now.ownID = ""
		}
		if err := now.save(cwd); err != nil {
			return err
		}
	}
	return errors.Join(errs...)
}

// psEntry is a container in docker compose ps --format json.
type psEntry struct {
	Name, Service, State, Health, Status, Labels string
	ExitCode                                     int
}

// serviceEntries is parsePS without one-off containers: a stray run --rm
// (an import's, still running) must not stand for its service, or a
// stopped service would read as running and never be started again.
func serviceEntries(out []byte) ([]psEntry, error) {
	entries, err := parsePS(out)
	return slices.DeleteFunc(entries, psEntry.oneOff), err
}

// parsePS reads docker compose ps --format json: one object per line, or
// an array (older compose).
func parsePS(out []byte) ([]psEntry, error) {
	out = bytes.TrimSpace(out)
	var entries []psEntry
	if len(out) == 0 {
		return nil, nil
	}
	if out[0] == '[' {
		err := json.Unmarshal(out, &entries)
		return entries, err
	}
	for _, line := range bytes.Split(out, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var e psEntry
		if err := json.Unmarshal(line, &e); err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	return entries, nil
}

// serviceStates is the state of each service's container (docker compose
// ps: running, paused, exited...), a running one winning when a service
// has several.
func serviceStates(cwd string) (map[string]string, error) {
	entries, err := composeEntries(cwd)
	if err != nil {
		return nil, err
	}
	states := map[string]string{}
	for _, e := range entries {
		if states[e.Service] != "running" {
			states[e.Service] = e.State
		}
	}
	return states, nil
}

// waitHealthy waits until each of services is up (up), has failed (exited, dead, unhealthy or
// with no container: settled), or healthyTimeout passed, one failing never ending the wait for
// the others: a service whose healthcheck is still starting as another exits would be read as
// down. err names every one not up, by what it is (*notUpError), or is a reading that failed.
func waitHealthy(cwd string, services []string) error {
	deadline := time.Now().Add(healthyTimeout)
	down := &notUpError{state: map[string]string{}}
	for {
		entries, err := composeEntries(cwd, services...)
		if err != nil {
			return err
		}
		var waiting []string
		for _, name := range services {
			if _, failed := down.state[name]; failed {
				continue
			}
			switch st := downState(entries, name); {
			case st == "":
			case settled(st):
				down.state[name] = st
			default:
				waiting = append(waiting, name)
			}
		}
		if len(waiting) > 0 && time.Now().After(deadline) {
			for _, name := range waiting {
				down.state[name] = stateTimedOut
			}
			waiting = nil
		}
		if len(waiting) == 0 {
			for _, name := range services {
				if _, failed := down.state[name]; failed {
					down.names = append(down.names, name)
				}
			}
			if len(down.names) == 0 {
				return nil
			}
			return down
		}
		time.Sleep(time.Second)
	}
}

// The states of a service not up that are no container's own (downState).
const (
	// stateNone is a service with no container.
	stateNone = "none"
	// stateStarting is a running service whose healthcheck has not passed yet.
	stateStarting = "starting"
	// stateTimedOut is one still not up once healthyTimeout passed (waitHealthy).
	stateTimedOut = "timed-out"
)

// downState is what service is among entries when it is not up, "" when it is (up): a failure
// a wait does not change (settled: exited, dead, unhealthy, stateNone), else what it is on the
// way (stateStarting, restarting, created, paused...).
func downState(entries []psEntry, service string) string {
	if up(entries, service) {
		return ""
	}
	st := stateNone
	for _, e := range entries {
		switch {
		case e.Service != service:
		case e.State == "exited" || e.State == "dead":
			return e.State
		case e.Health == "unhealthy":
			return e.Health
		case e.State == "running":
			st = stateStarting
		default:
			st = e.State
		}
	}
	return st
}

// settled is whether a service in state st (downState) has failed, so no wait changes it.
func settled(st string) bool {
	return st == "exited" || st == "dead" || st == "unhealthy" || st == stateNone
}

// notUpError is services devopsy brought back that are not up, each by what it is (downState,
// stateTimedOut): the one wording of them, whoever waited (waitHealthy) or read them (bringBack).
type notUpError struct {
	names []string
	state map[string]string
}

// Error names each of e.names with what it is, those alike together: "db exited after
// starting", "db and files exited after starting, and app is unhealthy".
func (e *notUpError) Error() string {
	var states []string
	by := map[string][]string{}
	for _, n := range e.names {
		st := e.state[n]
		if _, seen := by[st]; !seen {
			states = append(states, st)
		}
		by[st] = append(by[st], n)
	}
	var parts []string
	for _, st := range states {
		names := report.Names(by[st])
		is := names.Pick("is", "are")
		var what string
		switch st {
		case "exited":
			what = "exited after starting"
		case stateNone:
			what = names.Pick("has no container", "have no containers")
		case stateStarting:
			what = is + " still starting"
		case stateTimedOut:
			what = names.Pick("was", "were") + " not healthy within " + strings.TrimSuffix(healthyTimeout.String(), "0s")
		default:
			what = is + " " + st
		}
		parts = append(parts, names.String()+" "+what)
	}
	if len(parts) > 2 {
		return strings.Join(parts[:len(parts)-1], ", ") + ", and " + parts[len(parts)-1]
	}
	return strings.Join(parts, ", and ")
}

// oneOff reports a compose run container (a hook's run --rm): ps lists
// it under its service, but it is not the service's container.
func (e psEntry) oneOff() bool {
	return strings.Contains(","+e.Labels+",", ",com.docker.compose.oneoff=True,")
}

// startStops starts what of names, a settle's leftover stop lines, is down (exited, created, or
// with no container, made anew), says it first with what left it so ("starting db and
// app: <what> left them stopped"), nothing where all of it runs, and waits until they are healthy.
// One whose container another image than the current release gives it runs (a release cut
// between its switch and its run step: its stopped set is the release before's containers) is
// made again (planStarts): compose start would run the old code under the new current (review
// round 6, a reboot mid-release). One running is left as it is: something started it since, and
// it is no longer devopsy's. back is what it started, down what of that is still down
// (bringBack).
func startStops(cwd string, names []string, what string) (back, down []string, err error) {
	down, err = bringBack(cwd, names, startOpts{exited: true, absent: true, recreate: true}, func(s starts) {
		if back = s.names; len(back) > 0 {
			names := report.Names(back)
			report.Info("starting " + names.String() + ": " + what + " left " + names.Pick("it", "them") + " stopped")
		}
	})
	return back, down, err
}

// startLeftDown starts what of names (services a release snapshot, a
// restore or a sync stopped or was to make) the run step left down, as
// far as the current release has them: a project's run step need not
// up every service, and nothing else would start them (review). Said,
// and a start that fails only warns: the release is live. It returns what is
// still down (bringBack: a service that exits again, or runs unhealthy, is down),
// which the caller keeps in the record for the next lock-taker.
func startLeftDown(cwd string, stops, makes []string, all bool) (down []string) {
	if len(stops) == 0 && len(makes) == 0 {
		return nil
	}
	names := append(slices.Clone(stops), makes...)
	_, services, err := cli.SyncServices(cwd, os.Environ())
	if err != nil {
		report.SayAll(report.WarnLevel, "", fmt.Errorf("reading the release's services: %w", err))
		return names
	}
	var have []string
	for _, s := range services {
		have = append(have, s.Name)
	}
	// Exited, or with no container: a restore's failure past its switch took them down, and
	// devopsy stopping them says they ran. One whose container another image than the release
	// now gives it made (another activation's) is made again (planStarts): compose start would
	// run the old image on that data (review).
	down, err = bringBack(cwd, intersect(stops, have), startOpts{exited: true, absent: true, recreate: true, all: all}, func(s starts) {
		if names := report.Names(s.names); len(names) > 0 {
			them := names.Pick("it", "them")
			report.Warn("starting " + names.String() + ": devopsy stopped " + them + " before the run step, which left " + them + " stopped")
		}
	})
	// What stays down is said as the operation's error once it ended, with the way to start it.
	sayStillDown(down, err, "stays down", "stay down")
	unmade, err := makeLeft(cwd, intersect(makes, have), all)
	sayStillDown(unmade, err, "still does not run", "still do not run")
	return append(down, unmade...)
}

// sayStillDown warns of err, what bringBack failed on with down still down: by its own words
// alone where it is what each of down is (*notUpError), which name them, else as down, then
// one or many (Names.Pick), then err.
func sayStillDown(down []string, err error, one, many string) {
	var left *notUpError
	switch {
	case err == nil:
	case errors.As(err, &left) && error(left) == err:
		report.SayErr(report.WarnLevel, err)
	default:
		names := report.Names(down)
		report.SayErr(report.WarnLevel, fmt.Errorf("%s %s: %w", names, names.Pick(one, many), err))
	}
}

// makeLeft makes names, a record's make lines, the one way (makeOpts), with all judging every
// one of them (startOpts.all): said, and noted as started again for what came up. down is what
// of them is still not up.
func makeLeft(cwd string, names []string, all bool) (down []string, err error) {
	o := makeOpts
	o.all = all
	var back []string
	down, err = bringBack(cwd, names, o, func(s starts) {
		if back = s.names; len(back) > 0 {
			report.Info("creating " + report.Names(back).String() + ", which an earlier operation did not create")
		}
	})
	if up := slices.DeleteFunc(slices.Clone(back), func(n string) bool { return slices.Contains(down, n) }); len(up) > 0 {
		goNote(filepath.Dir(cwd), activity.KindStartedAgain, func(l *activity.Line) { l.SetChanged(up) })
	}
	return down, err
}
