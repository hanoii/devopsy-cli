package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/images"
	"github.com/hanoii/devopsy-cli/internal/pathlock"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// gcLeftWarned is --gc's exit code when something is left to remove: what --dry-run lists,
// or what a removal skipped, could not remove or could not read. As --server-info's, for a
// timer or a monitor.
const gcLeftWarned = serverInfoWarned

// runGC implements devopsy @<server> --gc [--dry-run] [--yes]: what the server keeps that no
// release, --destroy or pruning removes, listed with its sizes in a session of its own
// (gcScope.find), asked about on the operator's machine, then removed by a second session,
// given the listing, which removes only what it listed and still goes, deciding each removal
// again under its lock (gcScope.remove): what came to go between the listing and the answer
// was never confirmed. --yes runs the second alone, removing what it finds; --dry-run the
// first alone, asking nothing.
func runGC(t *remote.Target, args []string) int {
	dry, yes := false, false
	for _, a := range args {
		switch a {
		case "--dry-run":
			dry = true
		case "--yes", "-y":
			yes = true
		default:
			return usage(t, cli.UsageError{Flag: "--gc", Word: a})
		}
	}
	remove := remote.GCScript(t, "remove-listed")
	if yes && !dry {
		return gcRemove(t, remote.GCScript(t, "remove"), nil)
	}
	// An older server refuses in this first session, before anything: it carries the
	// removal's needs too.
	var out bytes.Buffer
	code, err := remote.Call{Target: t, Script: remote.GCScript(t, "list"), Stdin: bytes.NewReader(nil), Stdout: &out, AlsoNeeds: remote.NeedsOf(remove)}.Run(context.Background())
	if err != nil {
		return failErr(err)
	}
	if code == remote.AskedAsProjectUser {
		refuseProjectUser(t, out.String(), "clean up the server", "--gc")
		return 1
	}
	if code != 0 {
		return code
	}
	var plan gcPlan
	if err := json.Unmarshal(out.Bytes(), &plan); err != nil {
		return failErr(fmt.Errorf("the server's devopsy answered what this one cannot read: %w", err))
	}
	es := plan.entries()
	newEntryTable(os.Stdout, styleFor(os.Stdout)).print(es)
	if plan.count() == 0 {
		report.Info("nothing to remove on " + t.Host)
		gcLeaves(t)
		if len(plan.Unread) > 0 {
			return gcLeftWarned
		}
		return 0
	}
	if dry {
		gcLeaves(t)
		return gcLeftWarned
	}
	if !atTerminal() {
		report.Fail(&report.Failure{Msg: "nothing removed: no terminal to confirm it on", Remedies: []report.Remedy{yesFix(commandWith(nil), false)}})
		return 1
	}
	if !report.Default().Confirm(stdinReader, "remove these?") {
		report.Error("nothing removed")
		return 1
	}
	return gcRemove(t, remove, out.Bytes())
}

// gcRemove runs --gc's removal (script), given the listing as the server's devopsy wrote it
// (none for --yes), then says what it leaves: its exit, gcLeftWarned when something is left to
// remove.
func gcRemove(t *remote.Target, script string, listing []byte) int {
	var out bytes.Buffer
	code, err := remote.Call{Target: t, Script: script, Stdin: bytes.NewReader(listing), Stdout: &out}.Run(context.Background())
	if err != nil {
		return failErr(err)
	}
	switch code {
	case remote.AskedAsProjectUser:
		refuseProjectUser(t, out.String(), "clean up the server", "--gc")
		return 1
	case sshLost:
		// Each removal stands alone: a cut run leaves only less to remove.
		lostRerun(t, "--gc may have stopped halfway there, each removal done or not begun", "--gc")
		return code
	}
	if code == 0 || code == gcLeftWarned {
		gcLeaves(t)
	}
	return code
}

// gcLeaves is --gc's last line: what it never removes is --server-info's to show.
func gcLeaves(t *remote.Target) {
	report.Say(report.InfoLevel, "--gc removes only what nothing on the server owns", nil,
		report.Hint("what it leaves, to look at:", "devopsy @"+targetRef(t)+" --server-info"))
}

// gcPlan is what --gc removes on a server, as its list finds it (gcScope.find): each kind in
// the order the removal goes, what it could not read in Unread, nothing of which is removed.
// Now is the server's time, which the ages count from.
type gcPlan struct {
	Now        time.Time     `json:"now"`
	Containers time.Duration `json:"containers_age"`
	BuildCache time.Duration `json:"build_cache_age"`
	OneOffs    []gcOneOff    `json:"one_offs,omitempty"`
	Builders   []gcBuilder   `json:"builders,omitempty"`
	Snapshots  []gcSnapshot  `json:"snapshots,omitempty"`
	Left       []gcLeft      `json:"left,omitempty"`
	Util       []gcTag       `json:"util,omitempty"`
	Dangling   gcDangling    `json:"dangling,omitzero"`
	Starts     []gcStarts    `json:"starts,omitempty"`
	Unread     []string      `json:"unread,omitempty"`
}

// gcStarts are a door project's lock files of ended generations of starts, the ones below its
// counter (generations.drained), the removal sweeping those no start holds (generations.sweep),
// or, Gone, the whole record of a project no project user is of (generations.gone), the
// removal taking it whole when it is still so (generations.forget).
type gcStarts struct {
	Project string `json:"project"`
	Files   int    `json:"files"`
	Gone    bool   `json:"gone,omitempty"`
}

// key is st as a listing names it, a gone project's record apart from its lock files.
func (st gcStarts) key() string {
	if st.Gone {
		return st.Project + " gone"
	}
	return st.Project
}

// gcOneOff is an exited one-off container (a compose run's) of a listed environment.
type gcOneOff struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	Project  string    `json:"project"`
	Finished time.Time `json:"finished"`
	Size     int64     `json:"size"`
}

func (c gcOneOff) words(now time.Time) string {
	return fmt.Sprintf("%s (%s), exited %s ago, %s", c.Name, c.Project, duration(now.Sub(c.Finished)), report.Bytes(c.Size))
}

// gcBuilder is a builder's build cache unused for the age, by its Name: the daemon's own (no
// Project), named for the Docker context the listing read it through (daemonBuilder), or a
// project user's project's (door.BuilderOf). Records is how many records go, Size what of
// them no image shares.
type gcBuilder struct {
	Name    string `json:"name,omitempty"`
	Project string `json:"project,omitempty"`
	Records int    `json:"records"`
	Size    int64  `json:"size"`
}

func (b gcBuilder) who() string {
	if b.Project == "" {
		return "the server's Docker"
	}
	return b.Name + " (" + b.Project + "'s builder)"
}

func (b gcBuilder) words(age time.Duration) string {
	return fmt.Sprintf("%s: %s unused for %s, %s of them no image shares", b.who(), plural(b.Records, "record"), duration(age), report.Bytes(b.Size))
}

// gcSnapshot is a release snapshot whose release is gone, of the environment Env
// (<project>/[<instance>/]<environment>) at Base.
type gcSnapshot struct {
	Env     string `json:"env"`
	Base    string `json:"base"`
	ID      string `json:"id"`
	Release string `json:"release"`
	Size    int64  `json:"size"`
}

func (s gcSnapshot) words() string {
	return fmt.Sprintf("%s %s, its release %s gone, %s", s.Env, s.ID, s.Release, report.Bytes(s.Size))
}

// gcLeft is a name a project's record of names left holds (images.Retried) that its retry
// removes now, the image's Size when it is the image's last name, which takes the image.
type gcLeft struct {
	images.Retried
	Last bool  `json:"last"`
	Size int64 `json:"size"`
}

func (l gcLeft) words() string {
	s := l.Ref + ", left by release " + l.Release + " of " + l.Name
	if l.Last {
		return s + ", " + report.Bytes(l.Size)
	}
	return s + ", a name only (the image has others)"
}

// gcTag is an old util image (remote.OldUtilTag) by its name Ref and its image's ID, its
// Size when the name is the image's last, which takes the image.
type gcTag struct {
	Ref  string `json:"ref"`
	ID   string `json:"id"`
	Last bool   `json:"last,omitempty"`
	Size int64  `json:"size,omitempty"`
}

func (t gcTag) words() string {
	if t.Last {
		return t.Ref + ", an old util image, " + report.Bytes(t.Size)
	}
	return t.Ref + ", an old util image, a name only (the image has others)"
}

// gcDangling is the dangling images no container uses, what docker image prune removes, by id.
type gcDangling struct {
	Images []gcImage `json:"images,omitempty"`
}

// gcImage is an image by its id, with Docker's size.
type gcImage struct {
	ID   string `json:"id"`
	Size int64  `json:"size"`
}

func (d gcDangling) size() int64 {
	n := int64(0)
	for _, i := range d.Images {
		n += i.Size
	}
	return n
}

// count is how many things the plan removes.
func (p gcPlan) count() int {
	return len(p.OneOffs) + len(p.Builders) + len(p.Snapshots) + len(p.Left) + len(p.Util) + len(p.Dangling.Images) + len(p.Starts)
}

// entries are the plan as --gc lists it: a key per kind, a line per thing with its size, what
// does not read warned, then the total.
func (p gcPlan) entries() []remote.StatusEntry {
	var es []remote.StatusEntry
	add := func(key string, lines ...string) {
		if len(lines) > 0 {
			es = append(es, remote.StatusEntry{Level: remote.StatusInfo, Key: key, Lines: lines})
		}
	}
	var lines []string
	total := int64(0)
	for _, c := range p.OneOffs {
		lines = append(lines, c.words(p.Now))
		total += c.Size
	}
	add("one-offs", lines...)
	lines = nil
	for _, b := range p.Builders {
		lines = append(lines, b.words(p.BuildCache))
		total += b.Size
	}
	add("build cache", lines...)
	lines = nil
	for _, s := range p.Snapshots {
		lines = append(lines, s.words())
		total += s.Size
	}
	add("snapshots", lines...)
	lines = nil
	for _, l := range p.Left {
		lines = append(lines, l.words())
		total += l.Size
	}
	for _, u := range p.Util {
		lines = append(lines, u.words())
		total += u.Size
	}
	if n := len(p.Dangling.Images); n > 0 {
		lines = append(lines, fmt.Sprintf("%s no container uses, %s", plural(n, "dangling image"), report.Bytes(p.Dangling.size())))
		total += p.Dangling.size()
	}
	add("images", lines...)
	lines = nil
	for _, st := range p.Starts {
		if st.Gone {
			lines = append(lines, st.Project+": the record of its starts, no project user's any more")
			continue
		}
		lines = append(lines, st.Project+": "+plural(st.Files, "lock file")+" of its starts that ended")
	}
	add("door", lines...)
	for _, u := range p.Unread {
		es = append(es, remote.StatusEntry{Level: remote.StatusWarning, Key: "not read", Lines: []string{u + ": nothing of it removed"}})
	}
	if p.count() > 0 {
		add("total", "up to "+report.Bytes(total))
	}
	return es
}

// gcPruneWait bounds a builder's prune: one that hangs would hold the builder's lock, and a
// remake of it waits on that lock.
const gcPruneWait = 10 * time.Minute

// gcScope is the server --gc goes over, as its deploy user: Docker by its command docker, the
// release root root, the ages of the server's gc: settings, the door's project users (nil for
// none), now. find fills in the rest, which remove decides by again.
type gcScope struct {
	docker string
	root   string
	ages   remote.ServerGC
	door   *remote.Door
	now    time.Time
	// names are the deploy user's environments' compose names, policies the project users'
	// door policies, by which a name is one of theirs (door.Policy.OwnName).
	names    map[string]bool
	policies []door.Policy
	// projects are the deploy user's project directories, bases its environments'.
	projects, bases []string
	// counts makes find --server-info's, run on a timer: counts only, never a size or the build
	// cache (docker system df -v, inspect --size, buildx, a walk of a snapshot), the one-offs
	// and the images in use from containers, as hostContainers read them (containersErr).
	counts        bool
	containers    []remote.HostContainer
	containersErr error
	// images are docker image ls' rows as --server-info read them for its own list, when it
	// did (imagesRead): the count's old util images come from them, never a second listing.
	images     []imageRow
	imagesErr  error
	imagesRead bool
	// listedAt is when what remove removes was listed, the server's time: the build cache goes
	// by the cutoff its listing had.
	listedAt time.Time
	// mode is the step's (list, remove, remove-listed): only the listing reads a project
	// user's builder's cache in find, booting it; the removals boot each one in remove, once.
	mode string
	// timing is the builders' waits (builderTiming), a test's own when set; self is the
	// devopsy that starts their stoppers (devopsyPath when "").
	timing builderTiming
	self   string
	// gens are the door's generations of starts, none without a door.
	gens generations
	// ctx ends a removal between two things (interruptible), never with none; removing is a
	// removal with something listed or unread, whose operation op is, opened (startServerOp)
	// before its first effect (open), till then one with no record holding its phase; went what
	// it removed, counted by kind (gcWent), freed their bytes, left how many things stay.
	ctx      context.Context
	removing bool
	op       *goOp
	opened   bool
	went     map[string]int
	freed    int64
	left     int
}

// gcPhases are a removal's phases (goOp.phase) in words, for an interrupt's.
var gcPhases = map[string]string{"one-offs": "the one-offs", "build-cache": "the build cache", "starts": "the starts' files", "snapshots": "the release snapshots", "images": "the images"}

// open starts the removal's operation (startServerOp) once, its phase kept, before its first
// effect: its first removal, a wait that may write a note (a snapshot's prune, the images'
// lock), a warning that something stays; a builder's prune only once it removed something
// (gone). A --gc --yes with nothing to remove but a builder's cache unused for less than its
// age writes nothing. Nothing for a listing, or a removal with nothing listed.
func (g *gcScope) open() {
	if g.opened || !g.removing {
		return
	}
	g.opened = true
	phase := g.op.phase
	g.op = startServerOp(activity.KindGC, nil)
	g.op.phase = phase
}

// stays counts n things that stay, each said as a warning where it stays (left).
func (g *gcScope) stays(n int) {
	if n <= 0 {
		return
	}
	g.open()
	g.left += n
}

// stay is a removal that failed, n things that stay (stays), said by warn (nil for nothing to
// say), read through the interrupt first: one that failed as the interrupt came (its docker
// ended by the same signal) is that interrupt, its error, never a thing that stays.
func (g *gcScope) stay(n int, warn func()) error {
	if err := g.interrupted(); err != nil {
		return err
	}
	g.stays(n)
	if warn != nil {
		warn()
	}
	return nil
}

// phase checks for an interrupt (interrupted) before the removal goes into phase: one that
// came in the phase before is said in it.
func (g *gcScope) phase(phase string) error {
	if err := g.interrupted(); err != nil {
		return err
	}
	g.op.phase = phase
	return nil
}

// The kinds of what --gc removes, in a line's order, counted (gcScope.gone).
const (
	gcWentOneOffs   = "one-off"
	gcWentBuilders  = "builder"
	gcWentSnapshots = "release snapshot"
	gcWentNames     = "image name"
	gcWentUtil      = "old util image"
	gcWentDangling  = "dangling image"
	gcWentStarts    = "starts"
	gcWentRecords   = "records"
)

// gcWentWords are what went in a line's words, each kind counted in its order: "3 one-offs",
// "the build cache of 2 builders", "the lock files of starts of 2 projects".
func gcWentWords(went map[string]int) []string {
	var out []string
	for _, k := range []string{gcWentOneOffs, gcWentBuilders, gcWentSnapshots, gcWentNames, gcWentUtil, gcWentDangling, gcWentStarts, gcWentRecords} {
		n := went[k]
		switch {
		case n == 0:
		case k == gcWentBuilders:
			out = append(out, "the build cache of "+plural(n, "builder"))
		case k == gcWentStarts:
			out = append(out, "the lock files of starts of "+plural(n, "project"))
		case k == gcWentRecords:
			out = append(out, "the records of starts of "+plural(n, "project"))
		default:
			out = append(out, plural(n, k))
		}
	}
	return out
}

// gone counts n things of kind removed, bytes their size as listed or as Docker counted them:
// the removal's first change, kept in its record as it goes, so a cut says what went.
func (g *gcScope) gone(kind string, n int, bytes int64) {
	if n <= 0 {
		return
	}
	if g.went == nil {
		g.went = map[string]int{}
	}
	g.went[kind] += n
	g.freed += bytes
	g.open()
	g.op.changed = true
	g.op.set(func(l *activity.Line) {
		l.SetChanged(gcWentWords(g.went))
		l.Freed = g.freed
	})
}

// interrupted is the removal's interrupt where one came (ctx), nil else: what is left stays
// for the next --gc.
func (g *gcScope) interrupted() error {
	if g.ctx == nil || g.ctx.Err() == nil {
		return nil
	}
	return fmt.Errorf("%w while removing %s: the rest stays, for the next --gc", errInterrupted, cmp.Or(gcPhases[g.op.phase], "what it found"))
}

// runGCStep implements the hidden GCStepFlag list|remove|remove-listed, as the deploy user on
// the server: remove removes what it finds, remove-listed only what of it the listing on stdin
// (list's output) listed.
func runGCStep(args []string) int {
	if len(args) != 1 || !slices.Contains([]string{"list", "remove", "remove-listed"}, args[0]) {
		return usage(nil, cli.WordsError(remote.GCStepFlag, args, "list|remove|remove-listed"))
	}
	var listing gcPlan
	if args[0] == "remove-listed" {
		// Read before anything: a listing cut short removes nothing.
		b, err := io.ReadAll(os.Stdin)
		if err == nil {
			err = json.Unmarshal(b, &listing)
		}
		if err != nil {
			return failErr(fmt.Errorf("nothing removed: the listing does not read: %w", err))
		}
	}
	r, err := remote.ReleaseSettings()
	if err != nil {
		return failErr(err)
	}
	d, err := remote.ServerDoor()
	if err != nil {
		return failErr(err)
	}
	g := &gcScope{docker: "docker", root: r.Root, ages: r.GC, door: d, now: time.Now(), mode: args[0]}
	if d != nil {
		g.gens = generations{doorDir: remote.DoorDir(), read: remote.ServerDoor}
	}
	plan := g.find()
	switch args[0] {
	case "list":
		if err := json.NewEncoder(os.Stdout).Encode(plan); err != nil {
			return failErr(err)
		}
		return 0
	case "remove-listed":
		plan, g.listedAt = plan.only(listing), listing.Now
	default:
		g.listedAt = plan.Now
	}
	// A removal with something to remove, or something unread, is an operation of the server's,
	// opened before its first effect (open), its interrupt taken between two removals.
	if plan.count() > 0 || len(plan.Unread) > 0 {
		ctx, stop := interruptible()
		defer stop()
		g.ctx, g.removing = ctx, true
	}
	// The projects' counts past their hour, all of them, each lock tried once.
	defer flushDoorTurns(remote.DoorDir(), time.Time{}, "")
	return g.remove(plan)
}

// only is what of p the listing listed too, each by its id: a one-off by its container's,
// a builder by its project and name (the daemon's by its context's), a release snapshot
// by its environment and id, a name left by its environment, name and image, an old util image
// by its name and image, a dangling image by its id. What p could not read stays in.
func (p gcPlan) only(listing gcPlan) gcPlan {
	p.OneOffs = keepListed(p.OneOffs, listing.OneOffs, func(c gcOneOff) string { return c.ID })
	p.Builders = keepListed(p.Builders, listing.Builders, func(b gcBuilder) string { return b.Project + "\x00" + b.Name })
	p.Snapshots = keepListed(p.Snapshots, listing.Snapshots, gcSnapshot.key)
	p.Left = keepListed(p.Left, listing.Left, func(l gcLeft) string { return leftKey(l.Retried) })
	p.Util = keepListed(p.Util, listing.Util, gcTag.key)
	p.Dangling.Images = keepListed(p.Dangling.Images, listing.Dangling.Images, func(i gcImage) string { return i.ID })
	p.Starts = keepListed(p.Starts, listing.Starts, gcStarts.key)
	return p
}

// keepListed are the things of found whose key one of listed has too.
func keepListed[T any](found, listed []T, key func(T) string) []T {
	keys := map[string]bool{}
	for _, x := range listed {
		keys[key(x)] = true
	}
	return slices.DeleteFunc(found, func(x T) bool { return !keys[key(x)] })
}

// key is a release snapshot by its environment and id.
func (s gcSnapshot) key() string { return s.Base + "\x00" + s.ID }

// key is an old util image by its name and image.
func (t gcTag) key() string { return t.Ref + "\x00" + t.ID }

// leftKey is a name a project's record left, by its environment, name and image.
func leftKey(r images.Retried) string { return r.Name + "\x00" + r.Ref + "\x00" + r.Image }

// find is what --gc removes now. Only what reads is listed, and only what a record or Docker's
// own rule gives, never what looks absent: a release root not mounted lists no environment, so
// nothing of it.
func (g *gcScope) find() gcPlan {
	p := gcPlan{Now: g.now, Containers: g.ages.Containers, BuildCache: g.ages.BuildCache}
	unread := func(what string, err error) {
		if err != nil {
			p.Unread = append(p.Unread, what+": "+report.OnOneLine(err.Error()))
		}
	}
	if err := exec.Command(g.docker, "version").Run(); err != nil {
		unread("Docker", errors.New("not answering"))
		return p
	}
	g.names = map[string]bool{}
	ps, err := ownProjects(g.root, doorTrees(g.root), ownedByMe)
	unread("the projects under "+g.root, err)
	g.projects = ps
	for _, pd := range ps {
		bases, err := envBases(g.root, pd)
		unread("the environments of "+pd, err)
		for _, b := range bases {
			if rel, err := filepath.Rel(g.root, b); err == nil {
				g.bases = append(g.bases, b)
				g.names[composeNameOf(filepath.ToSlash(rel))] = true
			}
		}
	}
	if g.door != nil && len(g.door.Users) > 0 {
		projects, err := serverProjects(doorProjects(g.door), g.root)
		unread("the project users' names", err)
		if err == nil {
			for _, who := range slices.Sorted(maps.Keys(g.door.Users)) {
				g.policies = append(g.policies, door.Policy{Project: g.door.Users[who].Project, User: who, Others: projects})
			}
		}
	}
	if g.counts {
		p.OneOffs, err = g.countedOneOffs()
	} else {
		p.OneOffs, err = g.oneOffs()
		bs, errs := g.builders()
		p.Builders = bs
		for _, e := range errs {
			p.Unread = append(p.Unread, report.OnOneLine(e.Error()))
		}
	}
	unread("the one-off containers", err)
	for _, b := range g.bases {
		sp := envSnapshotPaths(b)
		gone, err := goneSnapshots(sp)
		rel, _ := filepath.Rel(g.root, b)
		for _, rs := range gone {
			s := gcSnapshot{Env: filepath.ToSlash(rel), Base: b, ID: rs.id, Release: rs.release}
			if !g.counts {
				s.Size = treeBytes(filepath.Join(sp.snaps, rs.id))
			}
			p.Snapshots = append(p.Snapshots, s)
		}
		var f *report.Failure
		if errors.As(err, &f) {
			p.Unread = append(p.Unread, "the release snapshots of "+filepath.ToSlash(rel)+": "+report.OneLine(f))
		}
	}
	for _, pd := range g.projects {
		set := projectImages(pd, io.Discard)
		for _, r := range set.Retryable() {
			l := gcLeft{Retried: r}
			if !g.counts {
				// The set says nothing (io.Discard): what a held devopsy said goes on here.
				img, err := set.Docker.Inspect(r.Ref)
				report.Default().GoesOn(err)
				if err == nil && len(img.Tags) <= 1 {
					l.Last, l.Size = true, img.Size
				}
			}
			p.Left = append(p.Left, l)
		}
	}
	p.Util, err = g.oldUtil()
	unread("the old util images", err)
	p.Dangling, err = g.dangling()
	unread("the dangling images", err)
	if g.gens.doorDir != "" && !g.counts {
		drained, err := g.gens.drained()
		unread("the door's records of starts", err)
		gone, err := g.gens.gone()
		unread("the door's records of starts", err)
		for _, project := range slices.Sorted(maps.Keys(drained)) {
			if !slices.Contains(gone, project) {
				p.Starts = append(p.Starts, gcStarts{Project: project, Files: drained[project]})
			}
		}
		for _, project := range gone {
			p.Starts = append(p.Starts, gcStarts{Project: project, Gone: true})
		}
	}
	return p
}

// envSnapshotPaths are the snapshot paths of the environment at base, from the server's own
// settings (snapshotsOf): --gc's script exports no environment's.
func envSnapshotPaths(base string) snapshotPaths {
	snaps := snapshotsOf(base)
	return snapshotPaths{base: base, snaps: snaps, mirror: filepath.Join(snaps, remote.SnapshotMirror)}
}

// listed says whether a compose name is a listed environment's: a deploy user's environment
// directory's, or one under a project user's names (door.Policy.OwnName).
func (g *gcScope) listed(name string) bool {
	return g.names[name] || slices.ContainsFunc(g.policies, func(p door.Policy) bool { return p.OwnName(name) })
}

// countedOneOffs are the one-offs of containers that go (goes), as hostContainers read them,
// with no id and no size.
func (g *gcScope) countedOneOffs() ([]gcOneOff, error) {
	var cs []gcOneOff
	for _, c := range g.containers {
		o := gcOneOff{Project: c.Project, Finished: c.Finished}
		if g.goes(c.State, c.OneOff, o) {
			cs = append(cs, o)
		}
	}
	return cs, g.containersErr
}

// oneOffs are the one-off containers --gc removes: exited (a created one has no finish time),
// of a listed environment, finished more than the containers age ago (gcScope.goes).
func (g *gcScope) oneOffs() ([]gcOneOff, error) {
	out, err := exec.Command(g.docker, "ps", "-a", "-q", "--no-trunc", "--filter", "label=com.docker.compose.oneoff=True", "--filter", "status=exited").Output()
	if err != nil {
		return nil, dockerFailed("docker ps", err)
	}
	cs, err := g.inspectOneOffs(strings.Fields(string(out)))
	return slices.DeleteFunc(cs, func(c gcOneOff) bool { return c.ID == "" }), err
}

// inspectOneOffs are the containers ids as --gc judges them, each that does not go (goes)
// with no ID; one gone since its listing is none, and any other failure an error, with what
// it read.
func (g *gcScope) inspectOneOffs(ids []string) ([]gcOneOff, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	out, err := inspectAll(g.docker, ids, "container", "inspect", "--size", "--format", "{{json .}}")
	var cs []gcOneOff
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		var v struct {
			ID     string `json:"Id"`
			Name   string
			SizeRw int64
			State  struct {
				Status     string
				FinishedAt time.Time
			}
			Config struct{ Labels map[string]string }
		}
		if json.Unmarshal(sc.Bytes(), &v) != nil {
			continue
		}
		c := gcOneOff{ID: v.ID, Name: strings.TrimPrefix(v.Name, "/"), Project: v.Config.Labels["com.docker.compose.project"], Finished: v.State.FinishedAt, Size: v.SizeRw}
		if !g.goes(v.State.Status, v.Config.Labels["com.docker.compose.oneoff"] == "True", c) {
			c.ID = ""
		}
		cs = append(cs, c)
	}
	return cs, err
}

// goes says whether a container in state status, a one-off or not, goes: an exited one-off
// of a listed environment that finished more than the containers age ago.
func (g *gcScope) goes(status string, oneOff bool, c gcOneOff) bool {
	return status == "exited" && oneOff && !c.Finished.IsZero() && g.now.Sub(c.Finished) > g.ages.Containers && g.listed(c.Project)
}

// What docker buildx prune and du do, as Docker 29.9 and buildx 0.38 do it, tried on a
// throwaway daemon and a throwaway docker-container builder (BuildKit v0.34.2), and seen on a
// server's daemon and project builder:
//   - prune's --filter until=<duration> goes by when a record was last used, never when it was
//     made: a record made before the cutoff and used since stays;
//   - without -a it removes only the records of local sources and cache mounts; the layers
//     (regular records) go only with -a;
//   - a record stays while one built on it (its child) stays: prune removes the records no
//     child holds, then again what that freed, until a round removes nothing, each round's
//     cutoff taken anew;
//   - a child's removal marks its parent last used then when the child was made on it after
//     the parent's own last use (a build after the builder's restart reusing it, its use not
//     marked until then): that parent stays, and its own parents with it; one used again
//     when its child was made (the same builder's run) goes with its children;
//   - docker builder prune is buildx prune on the current builder (docker buildx use), which
//     may be any; the daemon's own, of the docker driver, is named for the current Docker
//     context (docker context show, daemonBuilder), whose daemon docker system df -v reads;
//   - on a docker-container builder that is not running (stopped, or made and never started),
//     prune and du fail with "driver not running" and never start it;
//   - du ignores --filter until, and prints its last use only in words ("2 weeks ago"):
//     the times come from the daemon (docker system df -v) for its own builder, and from
//     buildctl in a docker-container builder's container;
//   - BuildKit's own GC keeps, by default, local sources, cache mounts and git checkouts 48
//     hours, anything 60 days, then caps the space.
//
//   - BuildKit's own GC also runs a second after a builder boots, with no build;
//   - a cache hit marks only the last record a build used, its parents keeping their times,
//     held by it, with or without a stop of the builder in between.
//
// So --gc lists, per builder, the records prune -a --filter until removes (cacheGoing),
// booting a project user's builder that is stopped to read or prune it (onBuilder).

// cacheRecord is one record of a builder's build cache.
type cacheRecord struct {
	ID       string
	Parents  []string
	InUse    bool
	Shared   bool
	Size     int64
	LastUsed time.Time
	Created  time.Time
}

// cacheGoing is how many of records docker buildx prune -a --filter until=<age> removes at
// now, and what of them no image shares: each not in use and last used before the cutoff,
// whose every child goes too, none of them made on it after its last use.
func cacheGoing(records []cacheRecord, now time.Time, age time.Duration) (n int, size int64) {
	going := map[string]bool{}
	lastUsed := map[string]time.Time{}
	for _, r := range records {
		lastUsed[r.ID] = r.LastUsed
		if !r.InUse && !r.LastUsed.IsZero() && !r.LastUsed.After(now.Add(-age)) {
			going[r.ID] = true
		}
	}
	for changed := true; changed; {
		changed = false
		for _, r := range records {
			for _, p := range r.Parents {
				if going[p] && (!going[r.ID] || r.Created.After(lastUsed[p])) {
					delete(going, p)
					changed = true
				}
			}
		}
	}
	for _, r := range records {
		if going[r.ID] {
			n++
			if !r.Shared {
				size += r.Size
			}
		}
	}
	return n, size
}

// builders are the builders whose build cache --gc removes: the daemon's own, then each
// project user's project's (door.BuilderOf, under the door's BUILDX_CONFIG as the door makes
// them), read in the listing alone, each booted in turn (onBuilder), and in a removal each
// one with a container as a candidate it reads or prunes where it boots it; one never booted
// is left out, one with nothing to remove too, and one that does not read is an error.
func (g *gcScope) builders() ([]gcBuilder, []error) {
	var bs []gcBuilder
	var errs []error
	name, err := g.daemonBuilder()
	var rs []cacheRecord
	if err == nil {
		rs, err = g.daemonCache()
	}
	if err != nil {
		errs = append(errs, fmt.Errorf("the build cache of the server's Docker: %w", err))
	} else if n, size := cacheGoing(rs, g.now, g.ages.BuildCache); n > 0 {
		bs = append(bs, gcBuilder{Name: name, Records: n, Size: size})
	}
	if g.door == nil || g.door.Space == "" || len(g.door.Users) == 0 {
		return bs, errs
	}
	nodes, err := g.doorBuilders()
	if err != nil {
		return bs, append(errs, fmt.Errorf("the project users' builders: %w", err))
	}
	for _, who := range slices.Sorted(maps.Keys(g.door.Users)) {
		project := g.door.Users[who].Project
		name := door.BuilderOf(project)
		// No builder (no build yet, or its user ended), or one never booted, with no cache.
		if _, ok := nodes[name]; !ok || !g.builderBooted(project) {
			continue
		}
		// The removals read it where they prune it, under one boot (remove).
		if g.mode != "list" {
			bs = append(bs, gcBuilder{Name: name, Project: project})
			continue
		}
		var rs []cacheRecord
		err := g.onBuilder(project, func(held *os.File) (err error) {
			rs, err = g.builderCache(held, door.BuilderContainerOf(project))
			return err
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("the build cache of %s: %w", name, err))
			continue
		}
		if n, size := cacheGoing(rs, g.now, g.ages.BuildCache); n > 0 {
			bs = append(bs, gcBuilder{Name: name, Project: project, Records: n, Size: size})
		}
	}
	return bs, errs
}

// builderBooted says whether project's builder has a container, made at its first boot: one
// with none has no cache, and --gc boots none for nothing.
func (g *gcScope) builderBooted(project string) bool {
	_, ok := builderContainer(dockerRunner(g.docker, os.Environ(), g.timing.orServer().lock), project)
	return ok
}

// onBuilder runs act on project's builder, one builder at a time: under its lock shared, as a
// build uses it, its stopper started (the backstop for a --gc cut), booted, then, its lock let
// go, stopped unless a build holds it, before the next builder boots. act gets the lock's file,
// which every command it runs on the builder holds (builderCmd).
func (g *gcScope) onBuilder(project string, act func(held *os.File) error) error {
	t := g.timing.orServer()
	env := builderEnv(os.Environ(), g.door.Space)
	// Bootable first, as a build makes it: its network back after a prune, its container on it.
	run := dockerRunner(g.docker, env, t.lock)
	if err := builderBootable(run, g.door.Space, project, t); err != nil {
		return err
	}
	l, err := useBuilder(g.door.Space, project, cmp.Or(g.self, devopsyPath()), os.Environ(), t)
	if err != nil {
		return err
	}
	// What runs on the builder holds its lock too, as a build's compose does: a --gc cut mid-boot
	// frees its own hold, never the boot's, which would start the builder past its stopper.
	if _, err = outputWithin(g.builderCmd(l.File(), "buildx", "inspect", "--bootstrap", door.BuilderOf(project)), t.lock); err != nil {
		err = dockerFailed("docker buildx inspect --bootstrap", err)
	} else {
		err = act(l.File())
	}
	l.Close()
	g.stopAfterUse(project, env, t)
	return err
}

// builderCmd is a docker command on a project user's builder, under the door's BUILDX_CONFIG,
// holding held, the builder's lock onBuilder holds (its descriptor in ExtraFiles).
func (g *gcScope) builderCmd(held *os.File, args ...string) *exec.Cmd {
	c := exec.Command(g.docker, args...)
	c.Env = builderEnv(os.Environ(), g.door.Space)
	c.ExtraFiles = []*os.File{held}
	return c
}

// stopAfterUse stops project's builder after --gc's use when it takes its lock exclusive at
// once; refused, a build holds it, or its stopper took it first to stop it, so --gc waits for
// it shared and lets it go: past a stop, never beside one, the next builder boots. A stop that
// fails, or a wait past its bound, is a warning: the builder's stopper stays its backstop.
func (g *gcScope) stopAfterUse(project string, env []string, t builderTiming) {
	path := door.BuilderLockOf(g.door.Space, project)
	l, err := pathlock.Open(path)
	if err != nil {
		return
	}
	defer l.Close()
	taken, err := l.Try(syscall.LOCK_EX)
	if err != nil {
		return
	}
	if taken {
		if err := stopBuilder(g.docker, env, project, t.stop); err != nil {
			report.Warn(project+"'s builder stays up, its stopper to stop it", report.Default().Words(err))
		}
		return
	}
	w, err := builderLockWait(path, project+"'s builder being made or stopped", syscall.LOCK_SH, t.lock, 0, nil)
	if err != nil {
		report.Warn(project+"'s builder may still be stopping as the next one boots", report.Default().Words(err))
		return
	}
	if w != nil {
		w.Close()
	}
}

// builderNode is a builder's one node, as docker buildx ls names it: its name, which its
// container's name carries, and its status.
type builderNode struct{ Name, Status string }

// doorBuilders are the builders under the door's BUILDX_CONFIG, each to its node.
func (g *gcScope) doorBuilders() (map[string]builderNode, error) {
	cmd := exec.Command(g.docker, "buildx", "ls", "--format", "json")
	cmd.Env = builderEnv(os.Environ(), g.door.Space)
	out, err := cmd.Output()
	if err != nil {
		return nil, dockerFailed("docker buildx ls", err)
	}
	return builderNodes(out), nil
}

// daemonBuilder is the name of the daemon's own builder, the docker driver's, which buildx
// names for the current Docker context (docker context show): the daemon docker system df -v
// reads, never the deploy user's current builder (docker buildx use), which may be another's.
func (g *gcScope) daemonBuilder() (string, error) {
	out, err := exec.Command(g.docker, "context", "show").Output()
	if err != nil {
		return "", dockerFailed("docker context show", err)
	}
	name := strings.TrimSpace(string(out))
	if name == "" {
		return "", errors.New("docker context show named no context")
	}
	return name, nil
}

// daemonCache is the daemon's own builder's records, as the daemon gives them with their
// times (docker system df -v, the costliest of Docker's reads: it sizes every volume).
func (g *gcScope) daemonCache() ([]cacheRecord, error) {
	u, err := readDockerUsage(g.docker)
	if err != nil {
		return nil, err
	}
	var rs []cacheRecord
	for _, v := range u.BuildCache {
		r := cacheRecord{ID: v.ID, InUse: v.InUse == "true", Shared: v.Shared == "true", Size: parseDockerSize(v.Size)}
		if v.Parent != "" {
			r.Parents = []string{v.Parent}
		}
		r.Created, _ = time.Parse(dockerTime, v.CreatedAt)
		r.LastUsed, _ = time.Parse(dockerTime, cmp.Or(v.LastUsedAt, v.CreatedAt))
		rs = append(rs, r)
	}
	return rs, nil
}

// dockerUsage is docker system df -v as its {{json .}} prints it, its build cache: every value
// a string, sizes in Docker's units (parseDockerSize).
type dockerUsage struct {
	BuildCache []struct {
		ID, Parent, Size, LastUsedAt, CreatedAt string
		InUse, Shared                           string
	}
}

func readDockerUsage(docker string) (dockerUsage, error) {
	var u dockerUsage
	out, err := exec.Command(docker, "system", "df", "-v", "--format", "{{json .}}").Output()
	if err != nil {
		return u, dockerFailed("docker system df", err)
	}
	if err := json.Unmarshal(bytes.TrimSpace(out), &u); err != nil {
		return u, fmt.Errorf("docker system df: %w", err)
	}
	return u, nil
}

// dockerTime is how docker's formats print a time (Go's time.Time.String).
const dockerTime = "2006-01-02 15:04:05.999999999 -0700 MST"

// builderCache is a docker-container builder's records, by its container
// (door.BuilderContainerOf), as buildctl in it gives them with their times, bounded, holding
// held, the builder's lock (onBuilder).
func (g *gcScope) builderCache(held *os.File, container string) ([]cacheRecord, error) {
	out, err := outputWithin(g.builderCmd(held, "exec", container, "buildctl", "du", "--format", "{{json .}}"), g.timing.orServer().lock)
	if err != nil {
		return nil, dockerFailed("buildctl du", err)
	}
	var vs []struct {
		ID         string    `json:"id"`
		Parents    []string  `json:"parents"`
		InUse      bool      `json:"inUse"`
		Shared     bool      `json:"shared"`
		Size       int64     `json:"size"`
		CreatedAt  time.Time `json:"createdAt"`
		LastUsedAt time.Time `json:"lastUsedAt"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out), &vs); err != nil {
		return nil, fmt.Errorf("buildctl du: %w", err)
	}
	var rs []cacheRecord
	for _, v := range vs {
		last := v.LastUsedAt
		if last.IsZero() {
			last = v.CreatedAt
		}
		rs = append(rs, cacheRecord{ID: v.ID, Parents: v.Parents, InUse: v.InUse, Shared: v.Shared, Size: v.Size, LastUsed: last, Created: v.CreatedAt})
	}
	return rs, nil
}

// parseDockerSize reads a size as docker prints one (6.06MB, 4.096kB, 0B: units of 1000), 0
// when it cannot.
func parseDockerSize(s string) int64 {
	s = strings.TrimSpace(s)
	for i, unit := range []string{"PB", "TB", "GB", "MB", "kB", "B"} {
		if n, ok := strings.CutSuffix(s, unit); ok {
			f, err := strconv.ParseFloat(strings.TrimSpace(n), 64)
			if err != nil {
				return 0
			}
			for range 5 - i {
				f *= 1000
			}
			return int64(f)
		}
	}
	return 0
}

// oldUtil are the old util images (remote.OldUtilTag) no container uses, by their names, each
// with its image's size when it is the image's last name: devopsy's own images, which no
// release, --destroy or pruning removes, since only its util image's tag bump leaves them.
func (g *gcScope) oldUtil() ([]gcTag, error) {
	rows, err := g.images, g.imagesErr
	if !g.imagesRead {
		rows, err = imageRows(g.docker)
	}
	if err != nil {
		return nil, err
	}
	names := map[string]int{}
	var tags []gcTag
	for _, r := range rows {
		if !strings.Contains(r.Ref, "<none>") {
			names[r.ID]++
		}
		if remote.OldUtilTag(r.Ref) {
			tags = append(tags, gcTag{Ref: r.Ref, ID: r.ID, Size: r.Size})
		}
	}
	if len(tags) == 0 {
		return nil, nil
	}
	used, err := g.imagesUsed()
	if err != nil {
		return nil, err
	}
	tags = slices.DeleteFunc(tags, func(t gcTag) bool { return used[t.ID] })
	for i := range tags {
		if tags[i].Last = names[tags[i].ID] == 1; !tags[i].Last {
			tags[i].Size = 0
		}
	}
	return tags, nil
}

// removeOldUtil removes the old util images of tags that are still such and used by no
// container (removeStill), each counted and said as it goes; its error an interrupt's.
func (g *gcScope) removeOldUtil(tags []gcTag) error {
	return removeStill(g, "the old util images", tags, g.oldUtil, func(t gcTag) {
		g.gone(gcWentUtil, 1, t.Size)
		report.Info("removed " + t.words())
	})
}

// gcRemovable is an image --gc removes by docker image rm: by its key it is found again, by
// its ref removed, and by its name said when it stays.
type gcRemovable interface {
	key() string
	ref() string
	name() string
}

func (t gcTag) ref() string  { return t.Ref }
func (t gcTag) name() string { return t.Ref }

// key, ref and name are a dangling image's id, which is all it has.
func (i gcImage) key() string  { return i.ID }
func (i gcImage) ref() string  { return i.ID }
func (i gcImage) name() string { return "dangling image " + i.ID }

// removeStill removes what of listed still goes, decided again under the image lock by list,
// a new look, each by its key: docker image rm of its ref, without -f, which refuses one a
// container started on since, and takes only a name from an image that has others. went is
// told of each as it goes, before anything else is said of it. Each it cannot remove is warned
// of, the whole of what (the kind's words) when list fails, counted through the interrupt
// (gcScope.stay): its error an interrupt's.
func removeStill[T gcRemovable](g *gcScope, what string, listed []T, list func() ([]T, error), went func(T)) error {
	if len(listed) == 0 {
		return nil
	}
	now, err := list()
	if err != nil {
		return g.stay(len(listed), func() { report.SayErr(report.WarnLevel, fmt.Errorf("%s stay: %w", what, err)) })
	}
	for _, x := range listed {
		if !slices.ContainsFunc(now, func(y T) bool { return y.key() == x.key() }) {
			continue
		}
		if out, err := exec.Command(g.docker, "image", "rm", x.ref()).CombinedOutput(); err != nil {
			// Docker's own words, else its exit.
			why := report.OnOneLine(cmp.Or(string(out), err.Error()))
			if err := g.stay(1, func() { report.Warn(x.name()+" stays", why) }); err != nil {
				return err
			}
			continue
		}
		went(x)
	}
	return nil
}

// dangling are the dangling images no container uses, with their size as Docker counts it
// (none counted): what docker image prune removes.
func (g *gcScope) dangling() (gcDangling, error) {
	out, err := exec.Command(g.docker, "image", "ls", "-q", "--no-trunc", "--filter", "dangling=true").Output()
	if err != nil {
		return gcDangling{}, dockerFailed("docker image ls", err)
	}
	ids := slices.Compact(slices.Sorted(slices.Values(strings.Fields(string(out)))))
	if len(ids) == 0 {
		return gcDangling{}, nil
	}
	used, err := g.imagesUsed()
	if err != nil {
		return gcDangling{}, err
	}
	if g.counts {
		var d gcDangling
		for _, id := range ids {
			if !used[id] {
				d.Images = append(d.Images, gcImage{ID: id})
			}
		}
		return d, nil
	}
	out, err = inspectAll(g.docker, ids, "image", "inspect", "--format", "{{.Id}} {{.Size}}")
	if err != nil {
		return gcDangling{}, err
	}
	var d gcDangling
	for _, line := range strings.Split(string(out), "\n") {
		id, size, ok := strings.Cut(line, " ")
		if !ok || used[id] {
			continue
		}
		n, _ := strconv.ParseInt(size, 10, 64)
		d.Images = append(d.Images, gcImage{ID: id, Size: n})
	}
	return d, nil
}

// imagesUsed are the ids of the images a container uses, any state: counted, those of the
// containers hostContainers read.
func (g *gcScope) imagesUsed() (map[string]bool, error) {
	used := map[string]bool{}
	if g.counts {
		for _, c := range g.containers {
			used[c.Image] = true
		}
		return used, g.containersErr
	}
	out, err := exec.Command(g.docker, "ps", "-aq", "--no-trunc").Output()
	if err != nil {
		return nil, dockerFailed("docker ps", err)
	}
	if cs := strings.Fields(string(out)); len(cs) > 0 {
		out, err := inspectAll(g.docker, cs, "container", "inspect", "--format", "{{.Image}}")
		if err != nil {
			return nil, err
		}
		for _, id := range strings.Fields(string(out)) {
			used[id] = true
		}
	}
	return used, nil
}

// remove removes what the plan lists (removeAll) and ends its operation (op) with what went
// and what stays, an interrupt said. Its exit is gcLeftWarned when something stays: not read,
// skipped, or not removed; an interrupt's 130.
func (g *gcScope) remove(p gcPlan) int {
	if g.op == nil {
		g.op = &goOp{}
	}
	// g.op once removeAll returned: it opens the operation where something went or stays.
	if err := g.removeAll(p); err != nil {
		return g.op.exit(err, failErr(err))
	}
	g.op.set(func(l *activity.Line) { l.Left = g.left })
	g.op.ok()
	if g.left > 0 {
		return gcLeftWarned
	}
	return 0
}

// removeAll removes what the plan lists, in its order, each removal standing alone and decided
// again under its lock, never more than the plan: a cut run leaves only less to remove. What
// stays it counts (left); an interrupt between two removals ends it, its error.
func (g *gcScope) removeAll(p gcPlan) error {
	log := report.Default()
	// Its first effect, but for the builders' prunes, last, which open it only once one removed
	// something: on a clean server they are all it runs.
	if len(p.Unread) > 0 || p.count() > len(p.Builders) {
		g.open()
	}
	g.stays(len(p.Unread))
	for _, u := range p.Unread {
		log.Warn(u + ": nothing of it removed")
	}
	// 1. One-offs, decided again on a look of their own: docker rm without -f refuses one
	// started since, and never with -v, since a database's compose run keeps its data in an
	// anonymous volume.
	if err := g.phase("one-offs"); err != nil {
		return err
	}
	for _, c := range p.OneOffs {
		if err := g.interrupted(); err != nil {
			return err
		}
		now, err := g.inspectOneOffs([]string{c.ID})
		if err != nil || len(now) != 1 || now[0].ID == "" {
			continue
		}
		log.Info("removing one-off " + now[0].words(g.now))
		if out, err := exec.Command(g.docker, "rm", c.ID).CombinedOutput(); err != nil {
			// Docker's own words, else its exit.
			why := report.OnOneLine(cmp.Or(string(out), err.Error()))
			if err := g.stay(1, func() { log.Warn(now[0].Name+" stays", why) }); err != nil {
				return err
			}
			continue
		}
		g.gone(gcWentOneOffs, 1, now[0].Size)
	}
	// The door's lock files of ended starts, and the records of projects gone, each project's
	// decided again under its mutex.
	if err := g.phase("starts"); err != nil {
		return err
	}
	for _, st := range p.Starts {
		if err := g.interrupted(); err != nil {
			return err
		}
		if st.Gone {
			removed, err := g.gens.forget(st.Project)
			if removed && err == nil {
				log.Info("removed the record of " + st.Project + "'s starts, no project user's any more")
				g.gone(gcWentRecords, 1, 0)
			}
			if err != nil {
				if err := g.stay(1, func() { log.Warn("the record of "+st.Project+"'s starts stays", log.Words(err)) }); err != nil {
					return err
				}
			}
			continue
		}
		n, err := g.gens.sweep(st.Project)
		if n > 0 {
			log.Info("removed " + plural(n, "lock file") + " of " + st.Project + "'s starts that ended")
			g.gone(gcWentStarts, 1, 0)
		}
		if err != nil {
			if err := g.stay(1, func() { log.Warn("the lock files of "+st.Project+"'s starts that ended stay", log.Words(err)) }); err != nil {
				return err
			}
		}
	}
	// 2. Release snapshots whose release is gone, each environment under its snapshot lock,
	// a busy one skipped (its holder prunes), the image lock taken by each removal itself.
	if err := g.phase("snapshots"); err != nil {
		return err
	}
	ended, visited := false, []string(nil)
	for _, base := range uniqueBases(p.Snapshots) {
		visited = append(visited, base)
		if err := g.interrupted(); err != nil {
			return err
		}
		rel, _ := filepath.Rel(g.root, base)
		rel = filepath.ToSlash(rel)
		inBase := func(s gcSnapshot) bool { return s.Base == base }
		unlock, ok, err := trySnapshotLock(base)
		if err != nil || !ok {
			if err := g.stay(snapshotsStill(p.Snapshots, inBase), func() {
				log.Warn("the release snapshots of "+rel+" stay: a snapshot, a restore or a removal there holds them, and prunes them itself", errText(err)...)
			}); err != nil {
				return err
			}
			continue
		}
		r := &snapshotRemoval{ctx: g.ctx, cwd: filepath.Join(base, "current"), name: composeNameOf(rel), of: rel, p: envSnapshotPaths(base), wait: waitBound}
		listed := func(id, gone, why string) bool {
			i := slices.IndexFunc(p.Snapshots, func(s gcSnapshot) bool { return inBase(s) && s.ID == id })
			if i < 0 {
				return true // not listed: it stays
			}
			if !r.remove(id, gone, why) {
				return false
			}
			g.gone(gcWentSnapshots, 1, p.Snapshots[i].Size)
			return true
		}
		pruneGone(r.p, listed)
		unlock()
		if err := g.interrupted(); err != nil {
			return err
		}
		// What of it stayed (a removal that failed, said): a listed one gone meanwhile, by
		// another's prune, is none.
		if err := g.stay(snapshotsStill(p.Snapshots, inBase), nil); err != nil {
			return err
		}
		if r.ended {
			ended = true
			break
		}
	}
	if err := g.removeImages(p, ended, visited); err != nil {
		return err
	}
	return g.removeBuildCache(p)
}

// removeImages is a removal's images, under the exclusive image lock taken once: each
// project's record retried, the old util images, then the dangling images; never after a wait
// for that lock ended (ended, a snapshot's prune's, the environments it visited), which would
// wait again.
func (g *gcScope) removeImages(p gcPlan, ended bool, visited []string) error {
	log := report.Default()
	if err := g.phase("images"); err != nil {
		return err
	}
	imagesLeft := len(p.Left) + len(p.Util) + len(p.Dangling.Images)
	switch {
	case ended:
		return g.stay(snapshotsStill(p.Snapshots, func(s gcSnapshot) bool { return !slices.Contains(visited, s.Base) })+imagesLeft, func() {
			log.Warn("the server's images stayed busy: the other release snapshots and the images stay, for the next --gc")
		})
	case imagesLeft == 0:
	default:
		unlock, err := imagesLock{root: g.root, how: syscall.LOCK_EX, docker: g.docker, who: "--gc", doing: "removing"}.take(g.ctx, log)
		if err != nil {
			if err := g.interrupted(); err != nil {
				return err
			}
			g.stays(imagesLeft)
			log.SayErr(report.WarnLevel, fmt.Errorf("%w: the images stay, for the next --gc", err))
			return nil
		}
		defer unlock()
		listed := func(r images.Retried) bool {
			return slices.ContainsFunc(p.Left, func(l gcLeft) bool { return leftKey(l.Retried) == leftKey(r) })
		}
		for _, pd := range g.projects {
			set := projectImages(pd, errOut)
			// Each name counted as it goes, one that was its image's last with the image's size.
			set.RetryOnly(listed, func(r images.Retried) {
				size := int64(0)
				if i := slices.IndexFunc(p.Left, func(l gcLeft) bool { return leftKey(l.Retried) == leftKey(r) }); i >= 0 && p.Left[i].Last {
					size = p.Left[i].Size
				}
				g.gone(gcWentNames, 1, size)
			})
			for _, r := range set.Retryable() {
				if !listed(r) {
					continue
				}
				if err := g.stay(1, nil); err != nil {
					return err
				}
			}
		}
		if err := g.removeOldUtil(p.Util); err != nil {
			return err
		}
		return g.removeDangling(p.Dangling)
	}
	return nil
}

// removeBuildCache is a removal's build cache, last, decided by BuildKit itself, by the
// listing's cutoff.
func (g *gcScope) removeBuildCache(p gcPlan) error {
	log := report.Default()
	// Prune takes only a duration, so the time since the listing is added, a second over, so
	// that no record used after the cutoff goes.
	prune := func(b gcBuilder, held *os.File) error {
		// Taken at the prune itself: a builder's boot, and the previous one's stop, come between
		// the removal's start and its prune, and would move a cutoff taken before them past the
		// listing's.
		until := "until=" + (g.ages.BuildCache + time.Since(g.listedAt).Truncate(time.Second) + time.Second).String()
		// Each builder by the name its listing gave, the daemon's its context's (daemonBuilder).
		cmd := exec.Command(g.docker, "buildx", "prune", "--builder", b.Name, "-a", "-f", "--filter", until)
		if b.Project != "" {
			cmd = g.builderCmd(held, "buildx", "prune", "--builder", b.Name, "-a", "-f", "--filter", until)
		}
		log.Info("removing the build cache of " + b.who() + " unused for " + duration(g.ages.BuildCache))
		out, err := outputWithin(cmd, gcPruneWait)
		if err != nil {
			return dockerFailed("docker buildx prune", err)
		}
		freed := int64(0)
		for _, line := range strings.Split(string(out), "\n") {
			if v, ok := strings.CutPrefix(line, "Total:"); ok {
				freed = parseDockerSize(v)
				log.Info(b.who() + ": " + report.Bytes(freed) + " removed, as Docker counts it")
			}
		}
		// A builder whose prune removed nothing (its cache used again since the listing) is
		// none removed.
		if freed > 0 {
			g.gone(gcWentBuilders, 1, freed)
		}
		return nil
	}
	if err := g.phase("build-cache"); err != nil {
		return err
	}
	for _, b := range p.Builders {
		if err := g.interrupted(); err != nil {
			return err
		}
		var err error
		if b.Project == "" {
			err = prune(b, nil)
		} else {
			// A project user's builder, booted once: read here in remove, where something goes
			// is said only once it is known to.
			err = g.onBuilder(b.Project, func(held *os.File) error {
				if g.mode == "remove" {
					rs, err := g.builderCache(held, door.BuilderContainerOf(b.Project))
					if err != nil {
						return err
					}
					if n, _ := cacheGoing(rs, g.now, g.ages.BuildCache); n == 0 {
						return nil
					}
				}
				return prune(b, held)
			})
		}
		if err != nil {
			if err := g.stay(1, func() { log.Warn("the build cache of "+b.who()+" stays", log.Words(err)) }); err != nil {
				return err
			}
		}
	}
	return nil
}

// removeDangling removes the dangling images of d that are still dangling and used by no
// container (removeStill), by their ids, each counted as it goes, then saying how many and their
// size; its error an interrupt's.
func (g *gcScope) removeDangling(d gcDangling) error {
	var gone []gcImage
	err := removeStill(g, "the dangling images", d.Images, func() ([]gcImage, error) {
		now, err := g.dangling()
		return now.Images, err
	}, func(i gcImage) {
		g.gone(gcWentDangling, 1, i.Size)
		gone = append(gone, i)
	})
	if len(gone) > 0 {
		report.Info(fmt.Sprintf("removed %s, %s", plural(len(gone), "dangling image"), report.Bytes(gcDangling{Images: gone}.size())))
	}
	return err
}

// errText is err's text as a detail, none for nil.
func errText(err error) []string {
	if err == nil {
		return nil
	}
	return []string{err.Error()}
}

// snapshotsStill are how many of snaps that in says are still there, each a release snapshot
// that stays: one gone meanwhile (another's prune) is none.
func snapshotsStill(snaps []gcSnapshot, in func(gcSnapshot) bool) int {
	n := 0
	for _, s := range snaps {
		if in(s) && fileExists(filepath.Join(envSnapshotPaths(s.Base).snaps, s.ID)) {
			n++
		}
	}
	return n
}

// uniqueBases are the environments' directories of snapshots, once each, in order.
func uniqueBases(snaps []gcSnapshot) []string {
	var out []string
	for _, s := range snaps {
		if !slices.Contains(out, s.Base) {
			out = append(out, s.Base)
		}
	}
	return out
}

// trySnapshotLock takes the snapshot lock of the environment at base, as the scripts'
// snapshotLock does, if it is free now: ok false when another holds it. Taken, it removes the
// holding file a take killed outright left, as every holder does.
func trySnapshotLock(base string) (unlock func(), ok bool, err error) {
	f, err := os.OpenFile(filepath.Join(base, remote.SnapshotLockFile), os.O_WRONLY|os.O_CREATE, 0o666)
	if err != nil {
		return nil, false, err
	}
	if ok, err := tryFlock(f, syscall.LOCK_EX); !ok {
		f.Close()
		return nil, false, err
	}
	_ = os.Remove(filepath.Join(base, remote.SnapshotHoldingFile))
	return func() { pathlock.Release(f) }, true, nil
}
