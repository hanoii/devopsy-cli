package main

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// syncState records, next to syncLog, the services a sync or an import
// stopped ("stop db" lines), so restoring brings back those and leaves a
// service that was down before down (a maintenance stop). Written before
// the first stop, removed by a restore that brought everything back;
// absent, a sync restores its side's set (cli.DataStops), an import or
// --resolved nothing (its mark and record are written together).
const syncState = remote.SyncStateFile

// markIncomplete marks the environment at base as one no sync completed
// on, or whose import did not complete (remote.SyncIncompleteFile,
// remote.IncompleteLine): code and why say what happened, from the
// parent's address (a sync's: "" takes it from the sync's record or
// environment) or the imported service, op the operation it marks (its
// activity's id: this devopsy's, invocationOp, or a settle's the files'
// sync). An earlier mark gives its time (since when); keep leaves a sync's
// as it is, its op its own, and replaces an import's: the data is partly a
// sync's now. A mark written is noted (marked).
func markIncomplete(base, from, code, why, op string, keep bool) error {
	path := filepath.Join(base, remote.SyncIncompleteFile)
	since := time.Now().UTC().Format("2006-01-02 15:04:05")
	if old, err := os.ReadFile(path); err == nil {
		m := remote.ParseMark(string(old))
		if keep && !m.IsImport() {
			return nil
		}
		// An import's mark is timed at its latest write: --resolved keeps a
		// window that landed since, never one from an import before that a
		// retry then wrote over (review).
		if m.Since != "" && code != remote.IncompleteImport {
			since = m.Since
		}
	}
	if from == "" {
		// Who wrote it: the parent the gate named (remote.SyncOpenFile's
		// line, carried into the record), else this sync's.
		record, err := os.ReadFile(filepath.Join(base, remote.SyncTakenFile))
		if err != nil {
			record, _ = os.ReadFile(filepath.Join(base, remote.SyncStartedFile))
		}
		from, _, _ = strings.Cut(strings.TrimSpace(string(record)), " ")
		from = cmp.Or(from, os.Getenv(remote.SyncFromTargetEnv), "unknown")
	}
	line := remote.IncompleteLine(since, from, code, why, op)
	if err := os.WriteFile(path, []byte(line), 0o644); err != nil {
		return fmt.Errorf("marking %s as partial: %w", base, err)
	}
	markNote(base, activity.KindMarked, &remote.Incomplete{Code: code, From: from})
	return nil
}

// claimWrite claims the right to write into the child at base before
// the first write: the holder's gate of this sync (remote.SyncOpenFile,
// named by remote.SyncIDEnv) renamed to remote.SyncStartedFile, one
// rename or the holder's unlink winning (first: this is the sync's
// first write, which a reset wipes before), or a write of this sync
// claimed it already. Neither: the holder decided, and nothing may be
// written into it.
func claimWrite(base string) (first bool, err error) {
	id := os.Getenv(remote.SyncIDEnv)
	open, started := filepath.Join(base, remote.SyncOpenFile(id)), filepath.Join(base, remote.SyncStartedFile)
	if id != "" && os.Rename(open, started) == nil {
		return true, nil
	}
	if recordOf(started, id) {
		return false, nil
	}
	return false, report.Refused(fmt.Errorf("the child's side ended already (%s): nothing copied", base))
}

// childClaimed is whether sync id claimed the child's gate in its directory base (claimWrite):
// its record, taken by its holder or not, names it.
func childClaimed(base, id string) bool {
	return id != "" && (recordOf(filepath.Join(base, remote.SyncStartedFile), id) || recordOf(filepath.Join(base, remote.SyncTakenFile), id))
}

// filesSync is the sync whose gate or record path is, by the id its
// first line names ("<from> <id>"), "" where it does not read.
func filesSync(path string) string {
	data, _ := os.ReadFile(path)
	first, _, _ := strings.Cut(string(data), "\n")
	if f := strings.Fields(first); len(f) == 2 {
		return f[1]
	}
	return ""
}

// recordOf reports whether the gate or record at path is sync id's: its
// first line is "<from> <id>".
func recordOf(path, id string) bool {
	_, ok := gateOf(path, id)
	return ok
}

// gateOf is recordOf, with the address the sync is from.
func gateOf(path, id string) (from string, ok bool) {
	data, err := os.ReadFile(path)
	first, _, _ := strings.Cut(string(data), "\n")
	f := strings.Fields(first)
	if err != nil || len(f) != 2 || f[1] != id {
		return "", false
	}
	return f[0], true
}

// errDecided is a write into a child whose holder decided already: its
// record (remote.SyncStartedFile) is taken, or another sync's.
var errDecided = errors.New("the child's side decided already: this write does not count")

// recordWrite appends line (remote.WriterLine, remote.DoneLine) to the
// sync's record in the child's directory base, never creating it: once
// the holder took it, the write is not this sync's to make.
func recordWrite(base, line string) error {
	path := filepath.Join(base, remote.SyncStartedFile)
	if !recordOf(path, os.Getenv(remote.SyncIDEnv)) {
		return errDecided
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if errors.Is(err, os.ErrNotExist) {
		return errDecided
	}
	if err != nil {
		return fmt.Errorf("the sync's record: %w", err)
	}
	_, err = f.WriteString(line + "\n")
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("the sync's record: %w", err)
	}
	return nil
}

// opStopper is this process's own operation's record id (activity.RecordID), set by startOp
// whether or not it writes a record: what it stops is its own, never its script's.
var opStopper string

// stopper is what a stop line this process writes first names as the one that stopped its
// service: its own operation (opStopper), else the operation its script runs in
// (remote.StopperEnv), else "-", a process in none, whose lines no cut owns and only a settle
// starts.
func stopper() string {
	if opStopper != "" {
		return opStopper
	}
	if r, ok := scriptOp(); ok {
		return activity.RecordID(r.Kind, r.Pid)
	}
	return "-"
}

// scriptOp is the operation of the script this devopsy runs in, by its record's id
// (remote.StopperEnv, exported by the script's activity helpers), ok false where none names one:
// what a stop line, a note's pid and a removal's record are read from.
func scriptOp() (activity.RecordFile, bool) {
	r, ok := activity.ParseRecordName(activity.RecordPrefix + os.Getenv(remote.StopperEnv))
	if !ok || r.New || r.Taken {
		return activity.RecordFile{}, false
	}
	return r, true
}

// syncFirst is the record's line for a child's first release: it had no
// container at all when the sync started.
const syncFirst = "first"

// syncRecord is the record a sync or an import keeps (syncState):
// whether a sync started on a child's first release (no container at
// all: syncFirst), the services it stopped ("stop <name> <stopper>"
// lines, the stopper the record id of the process's operation that wrote
// it first, stopper: a cut owns only its own), those
// of them a sync stopped itself, by its id ("own <sync id> <name>": what
// a sync that writes nothing starts again; the rest is an earlier sync's
// or import's, kept down under a mark, else started by the next settle:
// settleStops), an import's hook while it runs ("writer
// <process group>", then " down" when its service was not running
// before the import: writerDown), and what a snapshot's stopped pass
// stopped ("snapshot <id> <name>": started again by its own end, or, a
// take killed outright, by the next settle unless the environment is
// marked: settleStops), and the services a finish go was to make that do
// not run ("make <name>": made by the next settle with no mark and no
// sync's files, or the next finish go, makeServices; kept by an abort;
// dropped once they run, and by a reset's wipe). A sync whose prepare got
// past its settle names itself ("sync <id>", startSyncState): its finish
// abort then restores the whole record, any other only its own lines.
// The first and sync lines are facts of a sync running, gone with its
// finish, or with the next settle that finds no sync's files.
type syncRecord struct {
	first      bool
	sync       string
	make       []string
	stops      []string
	stopBy     map[string]string
	own        []string
	ownID      string
	writers    []int
	writerDown bool
	snaps      []string
	snapID     string
}

// readSyncRecord reads the record; ok is false without one.
func readSyncRecord(cwd string) (rec syncRecord, ok bool) {
	state, err := os.ReadFile(filepath.Join(filepath.Dir(cwd), syncState))
	if err != nil {
		return rec, false
	}
	for _, line := range strings.Split(string(state), "\n") {
		action, name, _ := strings.Cut(line, " ")
		switch {
		case line == syncFirst:
			rec.first = true
		case action == "sync" && name != "":
			rec.sync = name
		case action == "stop":
			if svc, by, ok := strings.Cut(name, " "); ok && svc != "" && by != "" && !slices.Contains(rec.stops, svc) {
				rec.stops = append(rec.stops, svc)
				if rec.stopBy == nil {
					rec.stopBy = map[string]string{}
				}
				rec.stopBy[svc] = by
			}
		case action == "make" && name != "" && !slices.Contains(rec.make, name):
			rec.make = append(rec.make, name)
		case action == "own":
			if id, svc, ok := strings.Cut(name, " "); ok && svc != "" {
				rec.ownID = id
				rec.own = append(rec.own, svc)
			}
		case action == "snapshot":
			if id, svc, ok := strings.Cut(name, " "); ok && svc != "" && !slices.Contains(rec.snaps, svc) {
				rec.snapID = id
				rec.snaps = append(rec.snaps, svc)
			}
		case action == "writer":
			pgid, down, _ := strings.Cut(name, " ")
			if n, err := strconv.Atoi(pgid); err == nil {
				rec.writers = append(rec.writers, n)
				rec.writerDown = rec.writerDown || down == "down"
			}
		}
	}
	return rec, true
}

// startSyncState writes the record (syncState), naming this sync (its
// sync line), once its prepare settled and before it changes or asks
// anything: its finish abort restores the whole record only then
// (ofSync). The stops of one left by an earlier sync that could not
// restore stay: their services come back with this one's. first is what
// the sync finds now: an earlier first release's mark goes once
// containers exist.
func startSyncState(cwd string, first bool) error {
	rec, _ := readSyncRecord(cwd)
	rec.first, rec.sync = first, os.Getenv(remote.SyncIDEnv)
	return rec.write(cwd)
}

// ofSync is whether the record names the sync this devopsy runs in: its
// prepare got past its settle (startSyncState).
func (rec syncRecord) ofSync() bool {
	id := os.Getenv(remote.SyncIDEnv)
	return id != "" && rec.sync == id
}

// endSyncFacts drops the record's first and sync lines once the sync that
// wrote them finished: neither is read past its finish.
func endSyncFacts(cwd string) error {
	rec, ok := readSyncRecord(cwd)
	if !ok || !rec.ofSync() {
		return nil
	}
	rec.first, rec.sync = false, ""
	return rec.save(cwd)
}

// restoreOwnStops starts what a sync that wrote nothing stopped itself
// (the record's own lines with its id: none when its prepare failed
// before stopping, or another sync's) and keeps the rest recorded, for
// whatever settles next. own are its own lines, started or not, and down what of them is still
// down (bringBack), which stays recorded.
func restoreOwnStops(cwd string) (own, down []string, err error) {
	rec, ok := readSyncRecord(cwd)
	id := os.Getenv(remote.SyncIDEnv)
	if !ok || id == "" || rec.ownID != id {
		return nil, nil, nil
	}
	// A copy: the record's own lines change below, and DeleteFunc clears what it drops.
	own = slices.Clone(rec.own)
	down, err = bringBack(cwd, own, startOpts{exited: true}, func(s starts) {
		if len(s.start) > 0 {
			report.Info("starting " + strings.Join(s.start, ", ") + ": nothing was written into their data")
		}
	})
	up := func(name string) bool { return slices.Contains(own, name) && !slices.Contains(down, name) }
	rec.stops, rec.own = slices.DeleteFunc(rec.stops, up), slices.DeleteFunc(rec.own, up)
	if len(rec.own) == 0 {
		rec.ownID = ""
	}
	return own, down, errors.Join(err, rec.save(cwd))
}

// save writes the record, or removes it once it holds no line (empty).
func (rec syncRecord) save(cwd string) error {
	if rec.empty() {
		return removeIfThere(filepath.Join(filepath.Dir(cwd), syncState))
	}
	return rec.write(cwd)
}

// empty is whether the record holds no line: the one test of whether it goes rather than being
// written (save).
func (rec syncRecord) empty() bool {
	return !rec.first && rec.sync == "" && len(rec.stops)+len(rec.own)+len(rec.make)+len(rec.snaps)+len(rec.writers) == 0
}

// write replaces the record whole.
func (rec syncRecord) write(cwd string) error {
	var b strings.Builder
	if rec.first {
		b.WriteString(syncFirst + "\n")
	}
	if rec.sync != "" {
		b.WriteString("sync " + rec.sync + "\n")
	}
	for _, name := range rec.stops {
		by := rec.stopBy[name]
		if by == "" {
			by = stopper()
		}
		b.WriteString("stop " + name + " " + by + "\n")
	}
	for _, name := range rec.own {
		b.WriteString("own " + rec.ownID + " " + name + "\n")
	}
	for _, name := range rec.make {
		b.WriteString("make " + name + "\n")
	}
	for _, name := range rec.snaps {
		b.WriteString("snapshot " + rec.snapID + " " + name + "\n")
	}
	for _, pgid := range rec.writers {
		b.WriteString("writer " + strconv.Itoa(pgid))
		if rec.writerDown {
			b.WriteString(" down")
		}
		b.WriteString("\n")
	}
	path := filepath.Join(filepath.Dir(cwd), syncState)
	if err := os.WriteFile(path+".tmp", []byte(b.String()), 0o644); err != nil {
		return fmt.Errorf("recording the services to restore: %w", err)
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		return fmt.Errorf("recording the services to restore: %w", err)
	}
	return nil
}

// settleStops starts what an operation killed outright left stopped,
// unless the environment is marked (a mark keeps its set down): a take's
// snapshot lines, and the stop lines a push, an import before its mark
// or a release past its switch left (a release snapshot's, which
// release-record live made stop lines), and makes the services a finish
// go could not make (make lines). Every caller holds the release
// lock (a push and an export shared, with the sync lock) and runs it
// before it stops anything, so such a line is a leftover by
// construction, but for a killed sync holder's (its files are there:
// they become its mark) and the release's own stop lines inside its
// activation or a data hook (remote.HeldStopsEnv: the sync of a release that syncs
// settles past its switch). A start of stop lines that fails only warns
// and keeps them (a start gate refusing a link would fail every release
// that could remove it); a take's lines fail it as before.
func settleStops(cwd, base string) error {
	rec, ok := readSyncRecord(cwd)
	// A sync's claimed or taken record means its holder was killed while
	// the copy wrote: its stop lines keep the services off a copy that may
	// be half the parent's, and the settle after this marks it (review
	// round 6: started here first, the database ran on it before the mark).
	syncing := fileExists(filepath.Join(base, remote.SyncStartedFile)) || fileExists(filepath.Join(base, remote.SyncTakenFile))
	settles := len(rec.writers) == 0 && !syncing && os.Getenv(remote.HeldStopsEnv) == ""
	stops := len(rec.stops) > 0 && settles
	makes := len(rec.make) > 0 && settles
	// A first or sync line with no sync's files is a leftover (a sync's
	// finish drops its own): no settle reads it.
	leftover := func() error {
		if syncing || (!rec.first && rec.sync == "") {
			return nil
		}
		rec.first, rec.sync = false, ""
		return rec.save(cwd)
	}
	if !ok || (len(rec.snaps) == 0 && !stops && !makes) || readMark(base) != nil {
		return leftover()
	}
	// Only what the current release has: compose start refuses a service
	// it lacks (a release that dropped one, killed outright before its
	// release-record live, left it in the lines), as restoreServices does.
	_, services, err := cli.SyncServices(cwd, os.Environ())
	if err != nil {
		return err
	}
	var names []string
	for _, s := range services {
		names = append(names, s.Name)
	}
	if start := intersect(rec.snaps, names); len(start) > 0 {
		report.Info("starting what snapshot " + rec.snapID + ", cut off, left stopped: " + strings.Join(start, " "))
		if _, err := startStops(cwd, start); err != nil {
			return err
		}
		goNote(base, activity.KindStartedAgain, func(l *activity.Line) { l.Snapshot = rec.snapID; l.SetChanged(start) })
	}
	rec, _ = readSyncRecord(cwd)
	rec.snaps, rec.snapID = nil, ""
	if stops {
		start := intersect(rec.stops, names)
		if len(start) > 0 {
			report.Info("starting what an earlier operation left stopped: " + strings.Join(start, " "))
		}
		down, err := startStops(cwd, start)
		if err != nil {
			report.Warn(report.Default().Words(err), "they stay down, recorded, for the next release, sync, import or snapshot here to start")
		}
		if up := slices.DeleteFunc(slices.Clone(start), func(n string) bool { return slices.Contains(down, n) }); len(up) > 0 {
			goNote(base, activity.KindStartedAgain, func(l *activity.Line) { l.SetChanged(up) })
		}
		// What is still down stays, its own lines with it; what the release no longer has goes.
		gone := func(n string) bool { return !slices.Contains(down, n) }
		rec.stops, rec.own = slices.DeleteFunc(rec.stops, gone), slices.DeleteFunc(rec.own, gone)
		if len(rec.own) == 0 {
			rec.ownID = ""
		}
	}
	if makes {
		down, err := makeServices(cwd, services, rec.make, true)
		if err != nil && len(down) > 0 {
			report.Warn(report.Default().Words(err), "they stay down, recorded, for the next release, sync, import or snapshot here to make")
		}
		// What the release no longer has goes with what runs: nothing can make it.
		rec.make = down
	}
	ranOnData(cwd, base)
	if !syncing {
		rec.first, rec.sync = false, ""
	}
	return rec.save(cwd)
}

// ranOnData records in the data's history what the current release's
// data services run now, as img ran after a run step does: a settle that
// made one again on the image the release holds it on ran that image on
// the data (a release killed past its switch: OrbStack cuts, round 8),
// and a rollback would hold the data on the older one.
func ranOnData(cwd, base string) {
	rel := remote.ReleaseFile(filepath.Join(cwd, cli.ProjectDirName), "")
	if rel == "" {
		return
	}
	set, err := serverImages(cwd, composeName(cwd), errOut)
	if err != nil {
		report.SayErr(report.WarnLevel, fmt.Errorf("not recording what runs on the data: %w", err))
		return
	}
	_ = set.RanCut(base, rel)
}

// releaseRecord turns a release snapshot's lines in the record into the
// release's own stop lines once it is current (live), so a settle past
// the switch (a release that syncs runs one) never starts them; once the
// run step ended (done) those stop lines go.
func releaseRecord(cwd, how, next string) error {
	rec, ok := readSyncRecord(cwd)
	if !ok {
		return nil
	}
	if how == "done" {
		data, _ := os.ReadFile(filepath.Join(next, releaseStoppedFile))
		return startRecorded(cwd, strings.Fields(string(data)), false)
	}
	for _, name := range rec.snaps {
		if !slices.Contains(rec.stops, name) {
			rec.stops = append(rec.stops, name)
		}
	}
	rec.snaps, rec.snapID = nil, ""
	return rec.save(cwd)
}

// startRecorded is the record's one step once a run step past a switch went through, for each
// operation whose stops it may have left down (a release snapshot's, release-record done; a
// restore's, restored; a sync whose finish could not start them, --sync-services start-left):
// it starts what of names the record still names (its stop and make lines) that is down
// (startLeftDown), drops from the record what runs, keeps the rest for whatever takes the lock
// next (nothing else would start it), and names that to its script (leftDown). One step for
// all three, so a release with a snapshot's and a sync's stops starts them once, in one note.
func startRecorded(cwd string, names []string, all bool) error {
	rec, ok := readSyncRecord(cwd)
	if !ok {
		return nil
	}
	names = slices.DeleteFunc(slices.Clone(names), func(n string) bool { return !slices.Contains(rec.stops, n) && !slices.Contains(rec.make, n) })
	// A stop line is started as it is, a make line made (makeOpts); one that is both is started.
	stops := intersect(names, rec.stops)
	makes := slices.DeleteFunc(intersect(names, rec.make), func(n string) bool { return slices.Contains(stops, n) })
	down := startLeftDown(cwd, stops, makes, all)
	gone := func(n string) bool { return slices.Contains(names, n) && !slices.Contains(down, n) }
	rec.stops, rec.make, rec.own = slices.DeleteFunc(rec.stops, gone), slices.DeleteFunc(rec.make, gone), slices.DeleteFunc(rec.own, gone)
	if len(rec.own) == 0 {
		rec.ownID = ""
	}
	if err := rec.save(cwd); err != nil {
		return err
	}
	return leftDown(filepath.Dir(cwd), down)
}

// startLeft is --sync-services start-left: a sync whose finish accepted the copy but left
// services down, once its run step went through, starts what its record still names
// (startRecorded).
func startLeft(cwd string) int {
	if err := startRecorded(cwd, recordDown(cwd), true); errors.Is(err, errLeftDown) {
		return remote.LeftDownExit
	} else if err != nil {
		return failErr(err)
	}
	return 0
}

// errLeftDown is a step past the switch that went through but left services down, named in
// remote.LeftDownFile (leftDown): it exits remote.LeftDownExit.
var errLeftDown = errors.New("services left down")

// leftDown names down, services an operation stopped that did not start again, to its script
// in the environment's directory base, as errLeftDown; nil when none.
// recordDownNow is --sync-services still-down: what of the record's stop and make lines is not up
// (notUp), written for the script as leftDown writes it, starting nothing; 0 when all are up. A
// failed run step's end names what is down, which the run step may have started since the
// finish left it down.
func recordDownNow(cwd string) int {
	down, err := notUp(cwd, recordDown(cwd))
	if err == nil {
		err = leftDown(filepath.Dir(cwd), down)
	}
	if errors.Is(err, errLeftDown) {
		return remote.LeftDownExit
	} else if err != nil {
		return failErr(err)
	}
	return 0
}

func leftDown(base string, down []string) error {
	if len(down) == 0 {
		return nil
	}
	down = slices.Sorted(slices.Values(down))
	if err := os.WriteFile(filepath.Join(base, remote.LeftDownFile), []byte(strings.Join(down, " ")+"\n"), 0o644); err != nil {
		return err
	}
	return errLeftDown
}
