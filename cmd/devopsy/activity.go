package main

import (
	"bytes"
	"cmp"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/howto"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/setup"
)

// activityLog is the server's activity log as this devopsy writes it: the host's (activity.Path)
// in a release build, under remote.HostRootEnv in a development one only (deployUserHost), the
// lines it did not take counted beside the deploy user's server.yaml, and its counted lines there
// too (activityCounts). None for a project user, whose devopsy writes no line, none inside a
// door's request (inDoor), whose lines are the door's own (doorLines), and none on a server
// --server-setup never set up (no record, the one sign of one), which has no log to miss.
func activityLog() activity.Log {
	if asProjectUser() || inDoor {
		return activity.Log{}
	}
	return serverActivityLog()
}

// serverActivityLog is the server's log as its deploy user writes it, which says for the door too
// whether the server writes one (newDoorLines): none on a server never set up.
func serverActivityLog() activity.Log {
	if _, err := os.Stat(setup.RecordPath(remote.UserConfigFile())); err != nil {
		return activity.Log{}
	}
	return activity.Log{Path: deployUserHost().path(activity.Path), Unwritten: activityUnwrittenFile(), Counts: besideServerYAML(activityCounts)}
}

// activityCounts is the counter's file beside server.yaml (activity.Log.AppendCounted).
const activityCounts = "activity-counts"

// besideServerYAML is name's path beside the deploy user's server.yaml, "" with no home for it.
func besideServerYAML(name string) string {
	if c := remote.UserConfigFile(); c != "" {
		return filepath.Join(filepath.Dir(c), name)
	}
	return ""
}

// activityUnwritten is the file beside server.yaml that counts the lines the log did not take,
// "" with no home for it.
const activityUnwritten = "activity-unwritten"

// activityUnwrittenFile is that file's path, "" with no home for it.
func activityUnwrittenFile() string { return besideServerYAML(activityUnwritten) }

// activityUnwrittenOf is the count beside server.yaml of the lines the project's file named name
// (activity.ProjectFile) did not take, "" with no home for it: each project's file its own count,
// ended only by a line that file takes, so one project's lines taken never hide another's lost.
func activityUnwrittenOf(name string) string {
	if f := activityUnwrittenFile(); f != "" {
		return f + "-" + name
	}
	return ""
}

// projectsUnwritten are the projects' files' counts of lines not taken (activityUnwrittenOf),
// each by its project's name where the door's settings name its user, else by its file's.
func projectsUnwritten() []setup.ProjectUnwritten {
	base := activityUnwrittenFile()
	if base == "" {
		return nil
	}
	des, err := os.ReadDir(filepath.Dir(base))
	if err != nil {
		return nil
	}
	var out []setup.ProjectUnwritten
	var names map[string]string
	for _, de := range des {
		name, ok := strings.CutPrefix(de.Name(), activityUnwritten+"-")
		file := filepath.Join(filepath.Dir(base), de.Name())
		n := activity.UnwrittenCount(file)
		if !ok || n == 0 {
			continue
		}
		if names == nil {
			names = doorProjectFiles()
		}
		out = append(out, setup.ProjectUnwritten{Project: cmp.Or(names[name], name), Count: n, File: file})
	}
	return out
}

// doorProjectFiles are the door's users' projects by their file's name (doorProject): their
// project's id, else their login.
func doorProjectFiles() map[string]string {
	names := map[string]string{}
	d, err := remote.ServerDoor()
	if err != nil || d == nil {
		return names
	}
	for login, u := range d.Users {
		id, _, _ := readProjectID(door.ProjectIDFileOf(remote.DoorDir(), u.Project))
		names[cmp.Or(id, login)] = u.Project
	}
	return names
}

// activityLine is a line of kind and phase with what every line of this devopsy carries: the
// invocation's id (its session's, else its own), the login, what the session claims of who runs
// it (by, run) and the client's address (from), its process and the boot.
func activityLine(kind, phase string) activity.Line {
	by, run := remote.Claims(os.Getenv)
	return activity.Line{Op: invocationOp(), Kind: kind, Phase: phase, User: currentLogin().name, By: by, Run: run,
		From: sshFrom(os.Getenv("SSH_CONNECTION")), Pid: os.Getpid(), Boot: bootIDOf(deployUserHost())}
}

// setSides fills l's parent and child, the other side of a sync by its resolved address, each
// only where it is of its form (activity.Forms): a value a session or another server sent that
// is not is dropped, the line still written.
func setSides(l *activity.Line, parent, child string) {
	if activity.Fits("parent", parent) {
		l.Parent = parent
	}
	if activity.Fits("child", child) {
		l.Child = child
	}
}

// setService fills l's service only where name is of its form, a compose service's: a word an
// operator typed for one that is none is dropped, the line still written.
func setService(l *activity.Line, name string) {
	if activity.Fits("service", name) {
		l.Service = name
	}
}

// noteGaveUp writes a lock wait this process gave up (boundedWait's at its bound) as a
// lock-gave-up note: lock by its name, held the wait's words, its environment env where the
// wait's site knows it, else the release this devopsy runs in (waitEnv), what asked (goAsked).
// None where this server writes no log, a project user's among them (activityLog); inside a
// door's request, its writer's from begin on (doorWriter).
func noteGaveUp(lock, held, env string) {
	// The door's, through its request's writer, on the request's environment unless the wait's
	// site named one.
	if inDoor {
		doorGaveUp(doorWriter, lock, held, env)
		return
	}
	g := activityLog()
	if !g.On() {
		return
	}
	if env == "" {
		env = waitEnv()
	}
	if l, ok := gaveUpLine(env, lock, held, goAsked()); ok {
		g.Append(l)
	}
}

// waitEnv is the environment of the release this devopsy runs in, by its working directory's
// project (releasePlace), "" in none.
func waitEnv() string {
	wd, err := os.Getwd()
	if err != nil {
		return ""
	}
	dir, err := cli.FindProjectDir(wd)
	if err != nil {
		return ""
	}
	env, _ := releasePlace(dir)
	return env
}

// askedDid is what main runs, a compose word's verb or the kind of what it execs (cli.Plan.Did),
// kept before its start locks: what asked a wait for them.
var askedDid string

// openOps are the operations this process has open (openOp), the innermost last, each removed
// by its end (goOp.close): what runs when a wait is given up or a code is said; openOpsMu
// guards it, for the tests that run operations side by side in one process.
var (
	openOps   []*goOp
	openOpsMu sync.Mutex
)

// close takes op out of openOps, once: the operation it was opened inside is open again.
func (op *goOp) close() {
	openOpsMu.Lock()
	defer openOpsMu.Unlock()
	if i := slices.Index(openOps, op); i >= 0 {
		openOps = slices.Delete(openOps, i, i+1)
	}
}

// innermostOp is the operation this process has open innermost (openOps), nil for none.
func innermostOp() *goOp {
	openOpsMu.Lock()
	defer openOpsMu.Unlock()
	if n := len(openOps); n > 0 {
		return openOps[n-1]
	}
	return nil
}

// codeSaid is report's OnCode in devopsy's own process: a code said for the server's admin goes
// on the innermost operation open with a record, its end's code, its first one kept; with
// none, it is a note of its own (admin-code, counted), on the release this devopsy runs in
// (waitEnv). The code alone, never a value said with it. Nothing where this server writes no
// log (a project user's devopsy, the door, whose own hook is doorCodeSaid).
func codeSaid(c report.Code) {
	if op := innermostOp(); op != nil && op.f != nil {
		op.set(func(l *activity.Line) { l.Code = cmp.Or(l.Code, c.ID) })
		return
	}
	g := activityLog()
	if !g.On() {
		return
	}
	l := activityLine(activity.KindAdminCode, activity.PhaseNote)
	l.Env, l.Code = waitEnv(), c.ID
	g.AppendCounted(l)
}

// goAsked is what asked a wait this process gave up: the kind of the innermost operation it has
// open (openOps), else what asked for the script it runs in (remote.AskedEnv, its prelude's),
// else what main runs (askedDid), else the word devopsy was run with where it is one of
// devopsy's flags (cli.IsFlag, past -v and --ssh-option), never an argument nor a flag it passes
// to compose.
func goAsked() string {
	if op := innermostOp(); op != nil {
		return op.kind
	}
	if a := os.Getenv(remote.AskedEnv); a != "" {
		return a
	}
	if askedDid != "" {
		return askedDid
	}
	args := os.Args[1:]
	for n := cli.GlobalWord(args); n > 0; n = cli.GlobalWord(args) {
		args = args[n:]
	}
	if len(args) > 0 && strings.HasPrefix(args[0], "@") {
		args = args[1:]
	}
	if len(args) > 0 && cli.IsFlag(args[0]) {
		return args[0]
	}
	return ""
}

// invocationOp is the id this devopsy's lines carry: its session's, else its own.
func invocationOp() string {
	return cmp.Or(remote.SessionFrom(os.Getenv).Op, remote.Op)
}

// sshFrom is the client's address and port in SSH_CONNECTION's value (client address, client
// port, server address, server port), as a line's from takes it, "" for none.
func sshFrom(conn string) string {
	f := strings.Fields(conn)
	if len(f) != 4 {
		return ""
	}
	if from := net.JoinHostPort(f[0], f[1]); activity.Fits("from", from) {
		return from
	}
	return ""
}

// bootIDOf is h's kernel's boot id, "" where it cannot be read.
func bootIDOf(h setupHost) string {
	b, err := os.ReadFile(h.path("/proc/sys/kernel/random/boot_id"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// rotationRead is the activity log's rotation's file as read, and devopsy's text for it.
type rotationRead struct {
	setup.FileFact
	text string
}

// activityRead is the activity log's part of the setup's facts, as the deploy user (me) judges
// it: the log (setup.ActivityFact), its rotation's file against devopsy's text, and its
// refusals: the log's path where a root run may not act on it (setup.RefusalActivity, which
// the root run judges again), the rotation where logrotate or chattr is missing.
func activityRead(h setupHost, me login, r remote.Releases) (*setup.ActivityFact, rotationRead, []setup.Refusal) {
	a := &setup.ActivityFact{Group: setup.AdmGroup}
	gid := ""
	if _, admGID, member := groupOf(setup.AdmGroup, me.name); admGID != "" {
		gid = admGID
		a.Joins = me.uid != 0 && !member
	} else {
		// No adm: the log is the deploy user's group's, which reads it already.
		a.Group, gid, _ = groupOf(strconv.Itoa(os.Getgid()), me.name)
		a.Group = cmp.Or(a.Group, strconv.Itoa(os.Getgid()))
		gid = cmp.Or(gid, strconv.Itoa(os.Getgid()))
	}
	var refusals []setup.Refusal
	// refuse is the log's path refused, its first refusal alone: one is enough to stop it.
	refuse := func(msg string) {
		if len(refusals) == 0 {
			refusals = append(refusals, setup.Refusal{Item: setup.ItemActivity, Stops: setup.RefusalActivity,
				Message: msg + ": devopsy acts as root only on what no other user can change or name", Fix: "move it aside, then run --server-setup again"})
		}
	}
	dir := h.path(activity.Dir)
	if why := swappable(dir, me.uid); why != "" {
		refusals = append(refusals, setup.Refusal{Item: setup.ItemActivity, Stops: setup.RefusalActivity,
			Message: why + ", and devopsy acts as root only on a path no other user can change",
			Fix:     "make every directory above " + activity.Dir + " root's and writable by no one else, none of them a link"})
	}
	switch fi, err := os.Lstat(dir); {
	case err != nil:
		a.DirMissing = true
	case !fi.IsDir():
		refuse(activity.Dir + " is no directory")
	case !ownerIs(fi, h.rootUID()):
		// Only root's is taken: another's may hold names its owner put there.
		refuse(activity.Dir + " is not root's directory")
	case fi.Mode().Perm()&0o022 != 0:
		// Nor one another user may write: it may hold names they put there, and they could
		// swap the log while the root run acts on it.
		refuse(activity.Dir + " is writable by others than root")
	default:
		a.DirWrong = !owned(fi, h.rootUID(), strconv.Itoa(os.Getgid()), os.ModeDir|setup.ActivityDirMode)
	}
	log := h.path(activity.Path)
	chattr := chattrThere()
	switch fi, err := os.Lstat(log); {
	case err != nil:
		a.FileMissing = true
	case !fi.Mode().IsRegular() || links(fi) > 1:
		refuse(activity.Path + " is no file of its own (a link, a file with other names, or no file)")
	default:
		a.FileWrong = !owned(fi, me.uid, gid, setup.ActivityFileMode)
		// A log not the deploy user's may not open to it: its flag is set again once its owner
		// is. Without chattr, the rotation's refusal says the log is not append-only either.
		if !a.FileWrong && chattr {
			a.Flag = appendOnly(log)
		}
		a.Size = fi.Size()
	}
	if !flagKept(h, dir) {
		a.Flag = setup.FlagUnsupported
	}
	switch fi, err := os.Lstat(h.path(activity.ProjectsDir)); {
	case err != nil:
		a.ProjectsMissing = true
	case !fi.IsDir():
		refuse(activity.ProjectsDir + " is a symbolic link or no directory")
	default:
		a.ProjectsWrong = !owned(fi, me.uid, strconv.Itoa(os.Getgid()), os.ModeDir|setup.ProjectsDirMode)
	}
	a.Unwritten = activity.UnwrittenCount(activityUnwrittenFile())
	a.ProjectsUnwritten = projectsUnwritten()
	user := cmp.Or(me.name, strconv.Itoa(me.uid))
	text := setup.LogrotateText(user, a.Group, r.Activity.MaxSize, r.Activity.MaxDays)
	rotation := rotationRead{fileFact(h, setup.ItemRotation, setup.LogrotateFile, text), text}
	if missing := missingTools(activityTool); len(missing) > 0 {
		// What goes without them: the first one's words, chattr's naming both.
		them := "it is"
		if len(missing) > 1 {
			them = "they are"
		}
		refusals = append(refusals, setup.Refusal{Item: setup.ItemRotation, Stops: setup.RefusalRotation,
			Message: "no " + strings.Join(missing, " or ") + " on this server: " + toolWithout(missing[0]) + ", and grows until " + them + " installed",
			Fix:     toolsFixText, Howto: howto.Tools})
	}
	return a, rotation, refusals
}

// flagKept says whether the server keeps the log's append-only flag: devopsy's root is the
// kernel's (the initial user namespace's, the only one CAP_LINUX_IMMUTABLE counts in), and
// the log's filesystem has the flag, read by lsattr on the nearest directory of that
// filesystem the deploy user may read, from the log's directory up (it may be missing, or
// closed to the deploy user, as after a change of deploy user). With no such directory, or no
// chattr (the rotation's refusal says so), it is taken as kept: only a filesystem read to
// have none is one without it.
func flagKept(h setupHost, dir string) bool {
	if !kernelRoot(h) {
		return false
	}
	if !chattrThere() {
		return true
	}
	var dev uint64
	known := false
	for {
		// Only a directory is opened: a pipe there would hold the open.
		if fi, err := os.Stat(dir); err == nil && fi.IsDir() {
			d := deviceOf(fi)
			if known && d != dev {
				return true
			}
			dev, known = d, true
			if f, err := os.Open(dir); err == nil {
				f.Close()
				return appendOnly(dir) != setup.FlagUnsupported
			}
		}
		if dir == filepath.Dir(dir) {
			return true
		}
		dir = filepath.Dir(dir)
	}
}

// deviceOf is the filesystem fi is on, 0 where it does not read.
func deviceOf(fi os.FileInfo) uint64 {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Dev) //nolint:unconvert // int32 on macOS
	}
	return 0
}

// kernelRoot says whether h's root is the kernel's: its user namespace the initial one, whose
// uid map is the whole range from 0 (a server that is itself a container's has another). A
// map that does not read (no /proc) counts as the initial one.
func kernelRoot(h setupHost) bool {
	b, err := os.ReadFile(h.path("/proc/self/uid_map"))
	if err != nil {
		return true
	}
	return slices.Equal(strings.Fields(string(b)), []string{"0", "0", "4294967295"})
}

// appendOnly is a file's append-only flag as lsattr reads it (e2fsprogs, with chattr):
// setup.FlagUnsupported where it reads none (its filesystem keeps no such flag, or no lsattr).
func appendOnly(path string) string {
	out, err := exec.Command("lsattr", "-d", path).Output()
	f := strings.Fields(string(out))
	if err != nil || len(f) == 0 {
		return setup.FlagUnsupported
	}
	if strings.Contains(f[0], "a") {
		return setup.FlagSet
	}
	return setup.FlagUnset
}

// links is fi's count of names (hard links), 1 where it does not read.
func links(fi os.FileInfo) uint64 {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Nlink)
	}
	return 1
}

// ownerIs says whether fi is uid's.
func ownerIs(fi os.FileInfo, uid int) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == uid
}

// rootUID is root's uid on h: 0, or under a host root (a development build's, the tests') the
// user devopsy runs as, which no one else can make an owner there.
func (h setupHost) rootUID() int {
	if h.root != "" {
		return os.Getuid()
	}
	return 0
}

// owned says whether fi is uid's, in group gid, of mode mode (its type included).
func owned(fi os.FileInfo, uid int, gid string, mode os.FileMode) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == uid && strconv.FormatUint(uint64(st.Gid), 10) == gid && fi.Mode()&(os.ModeType|os.ModePerm) == mode
}

// activityActions are what the log's root run does of it (remote.ActivityRootScript's words),
// none where nothing differs: a log made or put back is made append-only too, unless chattr is
// missing (the rotation's refusal says so) or the server keeps no flag (flagKept).
func activityActions(a *setup.ActivityFact) []string {
	var w []string
	if a.DirMissing || a.DirWrong {
		w = append(w, "dir")
	}
	if a.FileMissing || a.FileWrong {
		w = append(w, "log")
	}
	chattr := chattrThere()
	if chattr && a.Flag != setup.FlagUnsupported && (a.Flag == setup.FlagUnset || a.FileMissing || a.FileWrong) {
		w = append(w, "flag")
	}
	if a.Joins {
		w = append(w, "join")
	}
	if a.ProjectsMissing || a.ProjectsWrong {
		w = append(w, "projects")
	}
	return w
}

// activityPlan is what the log's root run would do: the log's actions (activityActions) and the
// rotation's text, "" to leave it, each only where its step goes.
func activityPlan(f setup.Facts, rd setupRead) (actions []string, rotate string) {
	if f.Activity != nil && f.Goes(setup.StepActivity) {
		actions = activityActions(f.Activity)
	}
	if changes, _ := f.FileChanges(setup.ItemRotation); changes && f.Goes(setup.StepRotation) {
		rotate = rd.rotation
	}
	return actions, rotate
}

// activityLeft says whether the log's step had something to put back and did not (a, what its
// run did): refused, not applied, or failed, each said with its own fix.
func activityLeft(f setup.Facts, a activityApplied) bool {
	if f.Activity == nil {
		return false
	}
	return !f.Goes(setup.StepActivity) || (len(activityActions(f.Activity)) > 0 && !a.log)
}

// chattrThere says whether the server has chattr, which sets the log's flag and which the
// rotation needs.
func chattrThere() bool { return !slices.Contains(missingTools(activityTool), "chattr") }

// activityRun is remote.ActivityRootScript's root run: writing the host's files, with
// CAP_LINUX_IMMUTABLE for the log's flag, no network and nothing else.
func activityRun(args ...string) hostRun {
	return hostRun{Write: true, Immutable: true, Script: remote.ActivityRootScript, Args: args}
}

// activityApplied is what the activity log's root run did: its lines, and which of its two
// steps went (rootRunDid), the only ones the check after the apply judges again.
type activityApplied struct {
	did          []string
	log, rotated bool
}

// applyActivity makes the activity log as its facts say (rd's), by its own root run: the log
// where its step goes, the rotation's text where it differs and its step goes, its failures
// said at level (remote.FailLevel). It says each change as the run prints it, in order with the run's
// own failures, and returns what went and the run's error.
func applyActivity(h setupHost, f setup.Facts, rd setupRead, level string) (activityApplied, error) {
	actions, rotate := activityPlan(f, rd)
	if len(actions) == 0 && rotate == "" {
		return activityApplied{}, nil
	}
	me := loginOn(h)
	group := ""
	if f.Activity != nil && f.Activity.Group == setup.AdmGroup {
		_, group, _ = groupOf(setup.AdmGroup, me.name)
	}
	owner := strconv.Itoa(os.Getuid()) + ":" + strconv.Itoa(os.Getgid())
	var out bytes.Buffer
	var a activityApplied
	say := func(l string) bool {
		switch l {
		case remote.ActivityLogFailed, remote.ActivityRotateFailed:
			// Said by the run.
			return true
		case remote.ActivityMadeDir, remote.ActivityOwnedDir, remote.ActivityMadeLog, remote.ActivityOwnedLog, remote.ActivityFlagged, remote.ActivityJoined, remote.ActivityMadeProjects, remote.ActivityOwnedProjects, remote.ActivityPutRotate:
			a.did = append(a.did, l)
		default:
			return false
		}
		switch l {
		case remote.ActivityMadeDir:
			report.Info("made " + activity.Dir + ", where devopsy keeps this server's activity log")
		case remote.ActivityOwnedDir:
			report.Info("gave " + activity.Dir + " back to root, its group the deploy user's")
		case remote.ActivityMadeLog:
			report.Info("made the activity log " + activity.Path)
		case remote.ActivityOwnedLog:
			report.Info("gave " + activity.Path + " back to the deploy user")
		case remote.ActivityFlagged:
			report.Info("made " + activity.Path + " append-only")
		case remote.ActivityJoined:
			report.Info("added " + cmp.Or(me.name, "the deploy user") + " to the " + setup.AdmGroup + " group, which reads the system's logs, the activity log's rotated files among them")
		case remote.ActivityMadeProjects:
			report.Info("made " + activity.ProjectsDir + ", where the door writes each project user's activity lines")
		case remote.ActivityOwnedProjects:
			report.Info("gave " + activity.ProjectsDir + " back to the deploy user")
		case remote.ActivityPutRotate:
			report.Info("wrote " + setup.LogrotateFile + ": the system's logrotate rotates the activity log")
		}
		return true
	}
	run := activityRun(h.root, owner, cmp.Or(me.name, strconv.Itoa(me.uid)), group, rotate, strings.Join(actions, " "), level)
	_, err := run.runSaid(&out, say, nil, func(err error) error { return fmt.Errorf("the activity log's run as root: %w", err) })
	a.log = rootRunDid(len(actions) > 0, err, out.String(), remote.ActivityLogFailed, remote.ActivityMadeDir, remote.ActivityOwnedDir, remote.ActivityMadeLog,
		remote.ActivityOwnedLog, remote.ActivityFlagged, remote.ActivityJoined, remote.ActivityMadeProjects, remote.ActivityOwnedProjects)
	a.rotated = rootRunDid(rotate != "", err, out.String(), remote.ActivityRotateFailed, remote.ActivityPutRotate)
	return a, err
}

// setupChanged names what an apply changed, by its steps' names, daemon.json's parts each by
// its own: the activity log's lines of --server-setup and --upgrade.
func setupChanged(parts []string, sysctls, mounts, deployUser, root, restarted bool, act activityApplied, firewall, shutdown bool) []string {
	var w []string
	if deployUser {
		w = append(w, string(setup.StepDeployUser))
	}
	if root {
		w = append(w, string(setup.StepRoot))
	}
	if sysctls {
		w = append(w, string(setup.StepSysctls))
	}
	if mounts {
		w = append(w, string(setup.StepMounts))
	}
	for _, p := range parts {
		w = append(w, "daemon.json's "+p)
	}
	if restarted {
		w = append(w, string(setup.StepRestart))
	}
	if slices.ContainsFunc(act.did, func(l string) bool { return l != remote.ActivityPutRotate }) {
		w = append(w, string(setup.StepActivity))
	}
	if slices.Contains(act.did, remote.ActivityPutRotate) {
		w = append(w, string(setup.StepRotation))
	}
	if firewall {
		w = append(w, string(setup.StepFirewall))
	}
	if shutdown {
		w = append(w, string(setup.StepShutdown))
	}
	return w
}

// setupLine writes the activity log's line of an apply of kind (activity.KindServerSetup,
// KindProjectUsersSetup), or, after an upgrade that replaced devopsy (from), the upgrade's, from
// that devopsy to this one; an --upgrade that replaced none applies as --server-setup does. Its
// result is the apply's (applyResult), its changed what it changed.
func setupLine(kind, from, result string, changed []string) {
	if from != "" {
		kind = activity.KindUpgrade
	}
	goLine(kind, result, func(l *activity.Line) {
		l.Was, l.V = from, version
		l.SetChanged(changed)
	})
}

// applyResult is an apply's result: busy where another setup held its lock past the wait, ok
// with no refusal or failure, refused where a refusal stopped it and nothing changed, else
// failed.
func applyResult(busy, refused bool, failures int, changed []string) string {
	switch {
	case busy:
		return activity.ResultBusy
	case !refused && failures == 0:
		return activity.ResultOK
	case failures == 0 && len(changed) == 0:
		return activity.ResultRefused
	}
	return activity.ResultFailed
}

// goLine writes a line of kind alone, the Go twin of a script's act_line: one end with no start
// and no record, with result and an empty env (the server's), set filling its own fields.
// Nothing where this server writes no log.
func goLine(kind, result string, set func(*activity.Line)) {
	l := activityLine(kind, activity.PhaseEnd)
	l.Result = result
	if set != nil {
		set(&l)
	}
	activityLog().Append(l)
}
