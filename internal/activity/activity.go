// Package activity is a server's activity log: one line as an operation ends, appended by the
// server's devopsy to one file per server (Path), read by --activity. A line is JSON in a fixed key order (Line), built from an
// operation's typed fields and its kind's words in the registry (Kinds), never from raw text.
//
// Rules: internals/activity.md.
package activity

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/hanoii/devopsy-cli/internal/gitrepo"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/update"
)

// Dir is the log's directory, root's, which --server-setup makes; Path the log in it, the
// deploy user's and append-only.
const (
	Dir  = "/var/lib/devopsy"
	Path = Dir + "/activity.log"
)

// Phases: a line as an operation starts, as it ends (alone for an operation of one line), a
// note within one (its kind says which), and what devopsy ran on a target, one line with no end
// (exec).
const (
	PhaseStart = "start"
	PhaseEnd   = "end"
	PhaseNote  = "note"
	PhaseExec  = "exec"
)

// Results of an end: ok, failed, refused (a check, before anything changed), cancelled (a
// drop, an interrupt or a silence before anything live changed), busy (a lock waited for in
// vain), cut (written by the sweep, for an operation that ended with no end of its own); past
// a release's switch, each where it ended and what is wrong: live-step-failed (live, a step after
// it failed), live-services-down (live, services it stopped not started again), rolled-back (its
// run step failed, the previous release live again), rolled-back-down (current again, its restart
// failed or not run) and none-live (a first release's run step failed: nothing current).
const (
	ResultOK               = "ok"
	ResultFailed           = "failed"
	ResultRefused          = "refused"
	ResultCancelled        = "cancelled"
	ResultBusy             = "busy"
	ResultCut              = "cut"
	ResultLiveStepFailed   = "live-step-failed"
	ResultLiveServicesDown = "live-services-down"
	ResultRolledBack       = "rolled-back"
	ResultRolledBackDown   = "rolled-back-down"
	ResultNoneLive         = "none-live"
)

// Results are every result an end may carry.
var Results = []string{ResultOK, ResultFailed, ResultRefused, ResultCancelled, ResultBusy, ResultCut,
	ResultLiveStepFailed, ResultLiveServicesDown, ResultRolledBack, ResultRolledBackDown, ResultNoneLive}

// Where a cut operation was, as the sweep found it where --status does (Line.At): past its
// switch, in the restart of the release before after its failure, live with what follows its
// switch left (its after steps, the prune), taken down after its run step failed with no release
// before to go back to, its data left incomplete (a mark), what it stopped
// left down, or before its switch with nothing live changed; a reset in its wipe.
const (
	AtSwitch  = "switch"
	AtRestart = "restart"
	AtLive    = "live"
	AtDown    = "down"
	AtData    = "data"
	AtStopped = "stopped"
	AtBefore  = "before"
	// AtWipe is a reset cut while it emptied the child's data: only a reset completes it.
	AtWipe = "wipe"
	// AtCopied is a sync's holder or a reset cut past its complete copy, its finish accepted.
	AtCopied = "copied"
	// AtTars is a snapshot cut off past its stopped pass, its directory not yet renamed into
	// place: the next holder of the snapshot lock finishes or removes it.
	AtTars = "tars"
	// AtTaken is a snapshot cut off once in place: its pruning may not have run.
	AtTaken = "taken"
	// A destroy's, past its gate (before it, before), its own progress: cut off before the
	// environment's directory went (what it took down, its containers, volumes, data or images,
	// may be gone), while it removed that directory, with what was left of it still moved aside
	// (the next destroy there removes it), or once it went (its uid perhaps not freed).
	AtDestroying = "destroying"
	AtRemoving   = "removing"
	AtMovedAside = "moved-aside"
	AtRemoved    = "removed"
	// AtMadeAgain is the one place an end that is no cut carries: a destroy that went through
	// and found its environment made again (a release since) at its uid step, which leaves the
	// new environment its uid.
	AtMadeAgain = "made-again"
)

// Line is one line of the log, its keys in this order, the time first. Every field but T,
// Kind, Phase and Msg is left out when empty.
type Line struct {
	// T is the server's clock, UTC, in milliseconds (TimeFormat).
	T string `json:"t"`
	// As is the project user a line behind the door is about (sudo's SUDO_USER), Project that
	// user's project's id where the server has one (on a line of the deploy user's about a project
	// user too, For naming it), and Claim marks a line a project user's devopsy asked the door to
	// write, history and never evidence: none of the three is ever a caller's word. They come
	// first after T, so that a line cut short says whose it was in its first bytes.
	As      string `json:"as,omitempty"`
	Project string `json:"project,omitempty"`
	Claim   bool   `json:"claim,omitempty"`
	// Op is the invocation's id (OpPattern).
	Op    string `json:"op,omitempty"`
	Kind  string `json:"kind"`
	Phase string `json:"phase"`
	// Result is an end's; Step the step it failed in, and Exit the exit its operator saw (0 an
	// exit too), on an end that is not ok, StepExit the step's own where it is another (a run
	// step's 78, which its operator exits 1 for); At where a cut one was (AtSwitch and the
	// others).
	Result   string `json:"result,omitempty"`
	Step     string `json:"step,omitempty"`
	Exit     *int   `json:"exit,omitempty"`
	StepExit *int   `json:"step_exit,omitempty"`
	At       string `json:"at,omitempty"`
	// Env is the environment's directory form, <project>/[<instance>/]<environment>, empty for
	// a server's line.
	Env string `json:"env,omitempty"`
	// Release and Snapshot are what the operation is on, by id; Service the service, by name.
	Release  string `json:"release,omitempty"`
	Snapshot string `json:"snapshot,omitempty"`
	Service  string `json:"service,omitempty"`
	// Parent and Child are the other side of a sync, by its resolved address
	// (<server>:[<instance>/]<environment>, as the operator named it): where the data came
	// from, on the child's lines, and where it went, on the parent's.
	Parent string `json:"parent,omitempty"`
	Child  string `json:"child,omitempty"`
	// Mark is a mark's code (remote.IncompleteLine's), on a marked or cleared note.
	Mark string `json:"mark,omitempty"`
	// Took is an end's milliseconds, from its start's T.
	Took *int64 `json:"took,omitempty"`
	// V is the server's devopsy; Was the one before it, on an upgrade's line.
	V   string `json:"v,omitempty"`
	Was string `json:"was,omitempty"`
	// Commit, Branch, Dirty and Mode are an upload's, from the release's record: the checkout
	// it was made from, and whether it had changes not committed.
	Commit string `json:"commit,omitempty"`
	Branch string `json:"branch,omitempty"`
	Dirty  bool   `json:"dirty,omitempty"`
	Mode   string `json:"mode,omitempty"`
	// Role is a role note's. Prev is the release current again, on an end that went back, and
	// the release restarted, on a cut at its restart.
	Role string `json:"role,omitempty"`
	Prev string `json:"prev,omitempty"`
	// Down are the services an operation stopped that did not start again, on its left-down
	// note and its end.
	Down []string `json:"down,omitempty"`
	// DownMore counts the services Down leaves out (SetDown).
	DownMore int `json:"downmore,omitempty"`
	// Changed are what an operation changed, by name, the first MaxList (Count the rest).
	Changed []string `json:"changed,omitempty"`
	More    int      `json:"more,omitempty"`
	// Same are the names a --vars edit was asked and left as they were (a set's value already
	// so, an unset's name not there), by name, never a value, the first MaxList (SameMore the
	// rest).
	Same     []string `json:"same,omitempty"`
	SameMore int      `json:"same_more,omitempty"`
	// Verb is a compose word's, kept only where compose's own list has it; Command a project
	// command's name, or a capability's name and action; Redirected compose's own flags that
	// pointed it at another project or other files, by name, never their values; Interactive a
	// --shell with no command; TTY a line of what devopsy ran with a terminal on its stdin; Port
	// a forward's.
	Verb        string   `json:"verb,omitempty"`
	Command     string   `json:"command,omitempty"`
	Redirected  []string `json:"redirected,omitempty"`
	Interactive bool     `json:"interactive,omitempty"`
	TTY         bool     `json:"tty,omitempty"`
	Port        int      `json:"port,omitempty"`
	// What is what a read printed (ReadVars and the others); Shown that it printed values
	// unmasked.
	What  string `json:"what,omitempty"`
	Shown bool   `json:"shown,omitempty"`
	// Key, Comment and Restricted are an SSH key's, as the server wrote it: its SHA256
	// fingerprint, its comment (at most MaxComment bytes), and whether its options hold restrict,
	// no other option (a command= or a from= is a value). For is the project a project user is
	// of, by name (Project its id, below).
	Key        string `json:"key,omitempty"`
	Comment    string `json:"comment,omitempty"`
	Restricted bool   `json:"restricted,omitempty"`
	// KeysLine is the id of a keys file's line that holds no key (the LineID --ssh-keys removes
	// one by), on its removal's line, which has no Key.
	KeysLine string `json:"line,omitempty"`
	For      string `json:"for,omitempty"`
	// Lock, Held and Asked are a lock wait's that gave up: the lock, by its fixed name (Locks);
	// the wait's own words for what held it, at most MaxHeld bytes; what asked for it, an
	// operation's kind, devopsy's own flag or a compose verb, never an argument.
	Lock  string `json:"lock,omitempty"`
	Held  string `json:"held,omitempty"`
	Asked string `json:"asked,omitempty"`
	// Code is a message for the server's admin said (report.Code's id): an admin-code note's, and
	// an operation's end that said one. Freed and Left are --gc's: the bytes what it removed
	// held, as its listing and Docker counted them, and how many things it left.
	Code  string `json:"code,omitempty"`
	Freed int64  `json:"freed,omitempty"`
	Left  int    `json:"left,omitempty"`
	// Count, Hour and Last are a counted line's count (AppendCounted): how many more of its key
	// ran in the clock hour starting at Hour (HourFormat, RFC 3339 in UTC) after the one written
	// in full, the last at Last (TimeFormat); its words say the count alone (countWords).
	Count int    `json:"count,omitempty"`
	Hour  string `json:"hour,omitempty"`
	Last  string `json:"last,omitempty"`
	// Flags are a compose word's flags behind the door, by the names door.Verbs has them under,
	// never a value; Image and Digest an image the door fetched for a project, the reference
	// asked as door.Policy.Claimable took it and the digest of the manifest its registry served;
	// Capped the kind a not-written line stands for (DoorLines' caps).
	Flags  []string `json:"flags,omitempty"`
	Image  string   `json:"image,omitempty"`
	Digest string   `json:"digest,omitempty"`
	Capped string   `json:"capped,omitempty"`
	// User is the login that ran it, a fact, never a caller's word. By, From and Run are what the session claims: the operator
	// (remote.Whoami), the client's address and port, a CI run's URL.
	User string `json:"user,omitempty"`
	By   string `json:"by,omitempty"`
	From string `json:"from,omitempty"`
	Run  string `json:"run,omitempty"`
	// Msg is the line in words, from its kind's (Kind.Words).
	Msg string `json:"msg"`
	// Pid is the operation's process, Boot the kernel's boot id.
	Pid  int    `json:"pid,omitempty"`
	Boot string `json:"boot,omitempty"`
}

// TimeFormat is T's form.
const TimeFormat = "2006-01-02T15:04:05.000Z"

// Time is t as a line's T.
func Time(t time.Time) string { return t.UTC().Format(TimeFormat) }

// When is l's time, false when T does not read.
func (l Line) When() (time.Time, bool) {
	t, err := time.Parse(TimeFormat, l.T)
	return t, err == nil
}

// MaxList caps a list a line holds (Changed, Same): the first ones, and how many more.
const MaxList = 20

// SetDown puts names into l's Down, the first MaxList and the count of the rest (DownMore):
// a line past MaxLine is lost.
func (l *Line) SetDown(names []string) {
	if len(names) > MaxList {
		l.Down, l.DownMore = slices.Clone(names[:MaxList]), len(names)-MaxList
		return
	}
	l.Down, l.DownMore = slices.Clone(names), 0
}

// downWords is l's Down in words (serviceList).
func downWords(l Line) string {
	if len(l.Down)+l.DownMore == 0 {
		return "some services"
	}
	return serviceList(l.Down, l.DownMore)
}

// named is a thing's words by its noun and its name ("release 20261201120000"), or the noun
// alone ("a release") where the line names none: a claim's field the door dropped.
func named(noun, name string) string {
	if name == "" {
		return "a " + noun
	}
	return noun + " " + name
}

// nameOr is name, or words where the line names none: a claim's field the door dropped.
func nameOr(name, words string) string {
	if name == "" {
		return words
	}
	return name
}

// serviceList is a capped list of services (capList) in words, with the count of the rest,
// written as every list of services is (report.Names).
func serviceList(names []string, more int) string {
	if more > 0 {
		names = append(slices.Clone(names), fmt.Sprintf("%d more", more))
	}
	return report.Names(names).String()
}

// downWas is one when l's Down names one thing, else many: the words that agree with it.
func downWas(l Line, one, many string) string {
	if len(l.Down)+l.DownMore == 1 {
		return one
	}
	return many
}

// SetChanged puts names into l's list, the first MaxList and the count of the rest.
func (l *Line) SetChanged(names []string) {
	l.Changed, l.More = capList(names)
}

// SetSame puts names into l's Same, capped as SetChanged's.
func (l *Line) SetSame(names []string) {
	l.Same, l.SameMore = capList(names)
}

// capList is names' first MaxList and the count of the rest.
func capList(names []string) ([]string, int) {
	if len(names) > MaxList {
		return slices.Clone(names[:MaxList]), len(names) - MaxList
	}
	return slices.Clone(names), 0
}

// Kind is one kind of line in the registry: its name, and its words for a line (Msg).
type Kind struct {
	Name string
	// Phase is the kind's shape: PhaseStart for an operation (a start and an end), PhaseEnd for
	// one line alone, PhaseExec for what devopsy ran, PhaseNote for a note. The writer, the
	// counter and the view read it here, never from a list of their own.
	Phase string
	// Words is the line's Msg from its fields: lowercase, no final period.
	Words func(Line) string
	// CountKey is a counted kind's key for a line (AppendCounted): the line's fields its count
	// goes by, and false where this line is not counted; nil for a kind never counted.
	CountKey func(Line) (Line, bool)
	// OpenOnly is a note's that belongs only to an operation still open where it is (its start
	// before it, its end after it or not there), else is a row of its own: a lock wait given up
	// happens inside the operation that waits, or in none.
	OpenOnly bool
	// RecordCut is an operation's whose cut its sweep words from its record alone, reading
	// nothing of the place it ran in: a destroy's, whose environment may be gone, and the
	// server's, which run in none.
	RecordCut bool
	// Asked are the fields, by their JSON keys, an asked line of the kind may carry (Claimed),
	// nil for a kind a project user's devopsy never asks (NeverAsked).
	Asked []string
}

// The locks a wait gives up on (Line.Lock): an environment's release, snapshot and sync locks,
// the server's images', a keys file's, the server's setup's, the uid claims', a start lock, the
// project users' records'.
const (
	LockRelease      = "release"
	LockSnapshot     = "snapshot"
	LockSync         = "sync"
	LockImages       = "images"
	LockKeys         = "keys"
	LockSetup        = "setup"
	LockUIDs         = "uids"
	LockStart        = "start"
	LockProjectUsers = "project-users"
	LockActivity     = "activity"
)

// Locks are the locks' names, the only ones a line keeps.
var Locks = []string{LockRelease, LockSnapshot, LockSync, LockImages, LockKeys, LockSetup, LockUIDs, LockStart, LockProjectUsers, LockActivity}

// MaxHeld caps a lock-gave-up's Held.
const MaxHeld = 200

// The kinds.
const (
	KindServerSetup = "server-setup"
	KindUpgrade     = "upgrade"
	// The server's ordered stop at a shutdown, and the start after Docker's of what it stopped.
	KindShutdown = "shutdown"
	KindBoot     = "boot"
	// An activation's: a new release, a rollback, a full restore (a release made from a
	// snapshot); a snapshot's data restored under the current release (--no-code); a reload.
	KindRelease     = "release"
	KindRollback    = "rollback"
	KindRestore     = "restore"
	KindRestoreData = "restore-data"
	KindReload      = "reload"
	// Notes: a release's upload, a switch, a role that changed holder, a pruning that failed,
	// services stopped that did not start again.
	KindUpload   = "upload"
	KindSwitch   = "switch"
	KindRole     = "role"
	KindPrune    = "prune"
	KindLeftDown = "left-down"
	// A sync's: its holder on the child (a sync, a reset, the child started over), its push on
	// the parent; an --inherit, one line alone.
	KindSync    = "sync"
	KindReset   = "reset"
	KindPush    = "push"
	KindInherit = "inherit"
	// A --vars edit, one line alone: variables set, variables removed.
	KindVarsSet   = "vars-set"
	KindVarsUnset = "vars-unset"
	// An SSH key authorized or removed (--ssh-keys), one line alone a key, the deploy user's or a
	// project user's (For); a project user's processes ended once a key of its went.
	KindSSHKeyAdded      = "ssh-key-added"
	KindSSHKeyRemoved    = "ssh-key-removed"
	KindProjectUserEnded = "project-user-ended"
	// A lock wait that gave up, a note under the operation open around it, else a row alone.
	KindLockGaveUp = "lock-gave-up"
	// Notes of what marks and settles an environment: a mark written and removed, services an
	// operation cut off left stopped started again, an import's writer left running ended.
	KindMarked       = "marked"
	KindCleared      = "cleared"
	KindStartedAgain = "started-again"
	KindWriterEnded  = "writer-ended"
	// The data's operations: one service's data out (--export) and in (--import), an import
	// accepted as it is (--import --resolved); a snapshot taken (--snapshot), a release
	// snapshot's tars and pruning, snapshots removed, exported and imported.
	KindExport          = "export"
	KindImport          = "import"
	KindImportResolved  = "import-resolved"
	KindSnapshot        = "snapshot"
	KindReleaseSnapshot = "release-snapshot"
	KindSnapshotRemove  = "snapshot-remove"
	KindSnapshotExport  = "snapshot-export"
	KindSnapshotImport  = "snapshot-import"
	// Notes of what a holder of the snapshot lock settles and prunes: a snapshot cut off past its
	// stopped pass finished, one cut off before it was complete removed, one pruned.
	KindSnapshotFinished = "snapshot-finished"
	KindSnapshotDropped  = "snapshot-dropped"
	KindSnapshotPruned   = "snapshot-pruned"
	// The removals: an environment destroyed (--destroy), releases removed (--releases remove).
	KindDestroy        = "destroy"
	KindReleasesRemove = "releases-remove"
	// Notes of what removals and settles remove or recover: releases pruned past keep after an
	// activation, a release whose fetch was cut off marked failed, what a destroy cut off left
	// moved aside removed, a project's or instance's level left with no environment removed, or
	// emptied where it stays (--purge).
	KindPruned          = "pruned"
	KindFetchRecovered  = "fetch-recovered"
	KindMovedRemoved    = "moved-removed"
	KindLeftoverRemoved = "leftover-removed"
	KindLeftoverEmptied = "leftover-emptied"
	// What devopsy ran on a target (PhaseExec): a compose word, a project command, a typed
	// --capability, a --shell, a --shell-host, a --forward, a --destroy typed in place in a
	// release; and a read of an environment's values (a note, a row of its own).
	KindCompose        = "compose"
	KindCommand        = "command"
	KindCapability     = "capability"
	KindShell          = "shell"
	KindShellHost      = "shell-host"
	KindForward        = "forward"
	KindDestroyInPlace = "destroy-in-place"
	KindRead           = "read"
	// The server's own (Env empty): its clean-up (--gc), a project user added, removed and
	// destroyed (--project-users), operations with their records beside server.yaml; the project
	// users' setup and a reboot asked, one line alone; the server back on a new boot, and still
	// up past the reboot's bound, notes; a message for the admin said (report.Code), a note of
	// its own.
	KindGC                 = "gc"
	KindProjectUserAdd     = "project-user-add"
	KindProjectUserRemove  = "project-user-remove"
	KindProjectUserDestroy = "project-user-destroy"
	KindProjectUsersSetup  = "project-users-setup"
	KindReboot             = "reboot"
	KindRebooted           = "rebooted"
	KindStillUp            = "still-up"
	KindAdminCode          = "admin-code"
)

// What a read printed (Line.What): an environment's variables files (--vars), a child's read of
// its parent's (inherit), its variables (--env, the env capability), their definitions
// (--env-trace, --debug env), the imported values --debug labels and --debug imports print, and
// compose's own resolved config.
const (
	ReadVars       = "vars"
	ReadInherit    = "inherit"
	ReadEnv        = "env"
	ReadTrace      = "trace"
	ReadCapability = "capability"
	ReadDebug      = "debug"
	ReadLabels     = "labels"
	ReadImports    = "imports"
	ReadConfig     = "config"
)

// CountedVerbs are the compose words counted per key and hour (AppendCounted): what enters or
// copies out of a service's container. Every other word changes containers, each a line.
var CountedVerbs = []string{"exec", "run", "cp", "attach", "export"}

// What a level left with no environment held, a leftover note's changed: its .env, and the list
// of images its removals left for a later pruning.
const (
	LeftoverEnv    = ".env"
	LeftoverImages = "images-left"
)

// The mark codes a marked or cleared note carries (Line.Mark), remote.IncompleteLine's: a copy
// cut, a sync's holder killed before it decided, a complete copy whose finish failed, an import
// and a restore that did not complete.
const (
	MarkCopy    = "copy"
	MarkSettled = "settled"
	MarkFinish  = "finish"
	MarkImport  = "import"
	MarkRestore = "restore"
)

// Kinds is the registry, every kind once, which docs/activity.md lists: a line of another kind
// is never written, and a reader shows one it does not know by its Msg.
var Kinds = []Kind{
	{Name: KindServerSetup, Phase: PhaseEnd, Words: setupWords("the server's setup")},
	{Name: KindUpgrade, Phase: PhaseEnd, Words: func(l Line) string {
		w := "devopsy upgraded to " + l.V
		switch {
		case l.Was != "" && update.Newer(l.Was, l.V):
			// --upgrade <version> takes an older release too.
			w = "devopsy downgraded from " + l.Was + " to " + l.V
		case l.Was != "":
			w = "devopsy upgraded from " + l.Was + " to " + l.V
		}
		switch {
		case l.Result == ResultRefused:
			return w + ", its setup refused before anything changed"
		case l.Result == ResultBusy:
			return w + ", its setup not applied: another setup held the setup lock"
		case l.Result != ResultOK && l.Result != "":
			return w + ", its setup's apply failed"
		case len(l.Changed) > 0:
			return w + ", its setup applied: " + listWords(l)
		}
		return w
	}},
	{Name: KindShutdown, Phase: PhaseEnd, Words: func(l Line) string {
		switch {
		case l.Result == ResultRefused:
			return "nothing stopped for the server's shutdown: a check refused the stop"
		case len(l.Changed) == 0 && len(l.Down) == 0:
			return "nothing was running to stop for the server's shutdown"
		case len(l.Down) == 0:
			return "stopped for the server's shutdown: " + listWords(l)
		case len(l.Changed) == 0:
			return "nothing stopped for the server's shutdown; " + downWords(l) + " still ran, left for the system to kill"
		}
		return "stopped for the server's shutdown: " + listWords(l) + "; " + downWords(l) + " still ran, left for the system to kill"
	}},
	{Name: KindBoot, Phase: PhaseEnd, Words: func(l Line) string {
		w := "started again after the server's shutdown: " + listWords(l)
		switch {
		case l.Result == ResultRefused:
			return "nothing started again after the server's shutdown: Docker did not answer; devopsy-boot.service tries again at Docker's next start"
		case l.Result == ResultCut && len(l.Changed) == 0 && len(l.Down) == 0:
			return "nothing started again after the server's shutdown: the start was cut"
		case l.Result == ResultCut && len(l.Changed) == 0:
			return "nothing started again after the server's shutdown: the start was cut while " + downWords(l) + downWas(l, " was", " were") + " starting"
		case l.Result == ResultCut && len(l.Down) == 0:
			return w + "; then the start was cut"
		case l.Result == ResultCut:
			return w + "; then the start was cut while " + downWords(l) + downWas(l, " was", " were") + " starting"
		case len(l.Changed) == 0 && len(l.Down) == 0 && l.Result == ResultFailed:
			return "nothing started again after the server's shutdown: the containers in the shutdown's record could not be read from Docker"
		case len(l.Changed) == 0 && len(l.Down) == 0:
			return "nothing was down to start again after the server's shutdown"
		case len(l.Down) == 0:
			return w
		case len(l.Changed) == 0:
			return "nothing started again after the server's shutdown: " + downWords(l) + " did not start"
		}
		return w + "; " + downWords(l) + " did not start"
	}},
	{Name: KindRelease, Phase: PhaseStart, Words: operationWords},
	{Name: KindRollback, Phase: PhaseStart, Words: operationWords},
	{Name: KindRestore, Phase: PhaseStart, Words: operationWords},
	{Name: KindRestoreData, Phase: PhaseStart, Words: operationWords},
	{Name: KindReload, Phase: PhaseStart, Words: operationWords},
	{Name: KindUpload, Phase: PhaseNote, Words: func(l Line) string {
		w := named("release", l.Release) + " uploaded"
		if l.Mode != "" {
			w += " (" + l.Mode + " mode)"
		}
		switch {
		case l.Commit == "":
			return w + ", with no git commit"
		case l.Branch != "":
			w += ", from " + l.Branch + " at " + gitrepo.Short(l.Commit)
		default:
			w += ", from " + gitrepo.Short(l.Commit)
		}
		if l.Dirty {
			w += ", with changes not committed"
		}
		return w
	}},
	{Name: KindSwitch, Phase: PhaseNote, Words: func(l Line) string {
		if l.Release == "" {
			return "a release is now current"
		}
		return "current is now " + l.Release
	}},
	{Name: KindRole, Phase: PhaseNote, Words: func(l Line) string { return named("role", l.Role) + " taken by " + l.Env }},
	{Name: KindPrune, Phase: PhaseNote, Words: func(l Line) string {
		if l.Release == "" {
			return "pruning failed" + exitWords(l) + " after a release: the release is live"
		}
		return "pruning after release " + l.Release + " failed" + exitWords(l) + ": the release is live"
	}},
	{Name: KindLeftDown, Phase: PhaseNote, Words: func(l Line) string { return downWords(l) + " did not start again" }},
	{Name: KindSync, Phase: PhaseStart, Words: syncWords},
	{Name: KindReset, Phase: PhaseStart, Words: syncWords},
	{Name: KindPush, Phase: PhaseStart, Words: syncWords},
	{Name: KindInherit, Phase: PhaseEnd, Words: func(l Line) string {
		s := "the inherit from " + other(l.Parent)
		switch l.Result {
		case ResultOK:
			if len(l.Changed) == 0 {
				return "nothing inherited from " + other(l.Parent)
			}
			return "inherited from " + other(l.Parent) + ": " + listWords(l)
		case ResultRefused:
			return s + " refused before anything changed"
		case ResultCancelled:
			return s + " cancelled before anything changed"
		case ResultBusy:
			return s + " gave up waiting for a lock, nothing changed"
		}
		return s + " failed" + exitWords(l)
	}},
	{Name: KindVarsSet, Phase: PhaseEnd, Words: varsWords},
	{Name: KindVarsUnset, Phase: PhaseEnd, Words: varsWords},
	{Name: KindSSHKeyAdded, Phase: PhaseEnd, Words: keyWords},
	{Name: KindSSHKeyRemoved, Phase: PhaseEnd, Words: keyWords},
	{Name: KindProjectUserEnded, Phase: PhaseNote, Words: func(l Line) string {
		return "the processes of " + forWords(l) + " ended"
	}},
	{Name: KindLockGaveUp, Phase: PhaseNote, OpenOnly: true, Words: func(l Line) string {
		lock := "the " + l.Lock + " lock"
		w := "gave up waiting for " + lock
		// A project's activity lock is its turn: the door's lock of no one's operation.
		if l.Lock == LockActivity {
			w = "gave up waiting for the project's turn to write to the activity log"
		}
		held := l.Held
		// The wait's words that name the lock themselves (the start lock of env:shop:prod) say
		// it in its place, never after it.
		if rest, ok := strings.CutPrefix(held, lock); ok && l.Lock != LockActivity {
			w, held = "gave up waiting for "+lock+rest, ""
		}
		if l.Asked != "" {
			w = l.Asked + " " + w
		}
		if held != "" {
			w += " (" + held + ")"
		}
		return w
	}},
	{Name: KindMarked, Phase: PhaseNote, Words: func(l Line) string { return "marked: " + markWords(l) }},
	{Name: KindCleared, Phase: PhaseNote, Words: func(l Line) string { return "mark cleared: " + markWords(l) }},
	{Name: KindStartedAgain, Phase: PhaseNote, Words: func(l Line) string {
		w := nameOr(serviceList(l.Changed, l.More), "some services") + " started again, "
		if l.Snapshot != "" {
			return w + "left stopped by snapshot " + l.Snapshot + ", cut off"
		}
		return w + "left down by an earlier operation"
	}},
	{Name: KindWriterEnded, Phase: PhaseNote, Words: func(l Line) string {
		return "the writer an import of " + nameOr(l.Service, "a service") + " left running ended"
	}},
	{Name: KindExport, Phase: PhaseStart, Words: dataWords},
	{Name: KindImport, Phase: PhaseStart, Words: dataWords},
	{Name: KindImportResolved, Phase: PhaseStart, Words: dataWords},
	{Name: KindSnapshot, Phase: PhaseStart, Words: dataWords},
	{Name: KindReleaseSnapshot, Phase: PhaseStart, Words: dataWords},
	{Name: KindSnapshotRemove, Phase: PhaseStart, Words: removalWords},
	{Name: KindSnapshotExport, Phase: PhaseStart, Words: dataWords},
	{Name: KindSnapshotImport, Phase: PhaseStart, Words: dataWords},
	{Name: KindSnapshotFinished, Phase: PhaseNote, Words: func(l Line) string {
		return named("snapshot", l.Snapshot) + ", cut off past its stopped pass, finished"
	}},
	{Name: KindSnapshotDropped, Phase: PhaseNote, Words: func(l Line) string {
		return named("snapshot", l.Snapshot) + ", cut off before it was complete, removed"
	}},
	{Name: KindSnapshotPruned, Phase: PhaseNote, Words: func(l Line) string {
		if l.Release != "" {
			return named("release snapshot", l.Snapshot) + " pruned: its release " + l.Release + " is gone"
		}
		return named("snapshot", l.Snapshot) + " pruned past keep"
	}},
	{Name: KindDestroy, Phase: PhaseStart, RecordCut: true, Words: destroyWords},
	{Name: KindReleasesRemove, Phase: PhaseStart, Words: removalWords},
	{Name: KindPruned, Phase: PhaseNote, Words: func(l Line) string {
		if len(l.Changed) == 1 && l.More == 0 {
			return "release " + l.Changed[0] + " pruned past keep"
		}
		return "releases " + listWords(l) + " pruned past keep"
	}},
	{Name: KindFetchRecovered, Phase: PhaseNote, Words: func(l Line) string {
		return "the fetch of " + named("release", l.Release) + " was cut off: the release marked failed, what it fetched bookmarked"
	}},
	{Name: KindMovedRemoved, Phase: PhaseNote, Words: func(l Line) string { return "what a destroy cut off left moved aside removed" }},
	{Name: KindLeftoverRemoved, Phase: PhaseNote, Words: func(l Line) string {
		if w := leftoverWords(l); w != "" {
			return l.Env + " removed with " + w + ": no environment is left in it"
		}
		return l.Env + " removed: no environment is left in it"
	}},
	{Name: KindLeftoverEmptied, Phase: PhaseNote, Words: func(l Line) string {
		if w := leftoverWords(l); w != "" {
			return l.Env + " emptied of " + w + ": no environment is left in it, and it stays, in a directory not this user's"
		}
		return l.Env + " emptied: no environment is left in it, and it stays, in a directory not this user's"
	}},
	{Name: KindCompose, Phase: PhaseExec, Words: composeWords, CountKey: func(l Line) (Line, bool) {
		if !slices.Contains(CountedVerbs, l.Verb) {
			return Line{}, false
		}
		return Line{Kind: l.Kind, Phase: l.Phase, Env: l.Env, Release: l.Release, Verb: l.Verb, Service: l.Service, Redirected: l.Redirected, TTY: l.TTY, By: l.By, As: l.As, Project: l.Project}, true
	}},
	{Name: KindCommand, Phase: PhaseExec, Words: func(l Line) string { return named("project command", l.Command) + " ran" }},
	{Name: KindCapability, Phase: PhaseExec, Words: func(l Line) string { return named("capability", l.Command) + " ran" }},
	{Name: KindShell, Phase: PhaseExec, Words: shellWords, CountKey: func(l Line) (Line, bool) {
		if l.Interactive {
			return Line{}, false
		}
		return Line{Kind: l.Kind, Phase: l.Phase, Env: l.Env, Release: l.Release, Service: l.Service, TTY: l.TTY, By: l.By}, true
	}},
	{Name: KindShellHost, Phase: PhaseExec, Words: func(l Line) string {
		// A project user's with no environment opens in its release root too, its claim's env its
		// project's level.
		if l.Env == "" || strings.HasSuffix(l.Env, "/") {
			return "a shell opened on the host, in the release root"
		}
		return "a shell opened on the host, in the environment"
	}},
	{Name: KindForward, Phase: PhaseExec, Words: func(l Line) string {
		return fmt.Sprintf("a forward opened to %s's port %d", nameOr(l.Service, "a service"), l.Port)
	}, CountKey: func(l Line) (Line, bool) {
		return Line{Kind: l.Kind, Phase: l.Phase, Env: l.Env, Release: l.Release, Service: l.Service, Port: l.Port, By: l.By}, true
	}},
	{Name: KindDestroyInPlace, Phase: PhaseExec, Words: func(Line) string {
		return "a destroy in place started, of this environment's containers, volumes, built images and data"
	}},
	{Name: KindRead, Phase: PhaseNote, Words: readWords, CountKey: func(l Line) (Line, bool) {
		return Line{Kind: l.Kind, Phase: l.Phase, Env: l.Env, Release: l.Release, What: l.What, Shown: l.Shown, Child: l.Child, By: l.By}, true
	}},
	{Name: KindGC, Phase: PhaseStart, RecordCut: true, Words: gcWords},
	{Name: KindProjectUserAdd, Phase: PhaseStart, RecordCut: true, Words: projectUserWords},
	{Name: KindProjectUserRemove, Phase: PhaseStart, RecordCut: true, Words: projectUserWords},
	{Name: KindProjectUserDestroy, Phase: PhaseStart, RecordCut: true, Words: projectUserWords},
	{Name: KindProjectUsersSetup, Phase: PhaseEnd, Words: setupWords("the project users' setup")},
	{Name: KindReboot, Phase: PhaseEnd, Words: func(l Line) string {
		switch l.Result {
		case ResultOK:
			return "the reboot asked, systemd took it"
		case ResultRefused:
			return "the reboot refused before anything changed"
		}
		return "the reboot failed" + exitWords(l) + ": the server did not reboot"
	}},
	{Name: KindRebooted, Phase: PhaseNote, Words: func(Line) string { return "the server came back, on a new boot" }},
	{Name: KindStillUp, Phase: PhaseNote, Words: func(Line) string {
		return "the server was still up when --reboot stopped waiting for it to go down"
	}},
	{Name: KindAdminCode, Phase: PhaseNote, Words: func(l Line) string {
		if c, ok := report.CodeOf(l.Code); ok {
			return "said for the admin: " + c.Msg()
		}
		return "said for the admin: " + l.Code
	}, CountKey: func(l Line) (Line, bool) {
		return Line{Kind: l.Kind, Phase: l.Phase, Env: l.Env, Code: l.Code, As: l.As, Project: l.Project, Claim: l.Claim}, true
	}},
}

func init() { Kinds = append(Kinds, doorKinds...) }

// setupWords are an apply's words, what its subject: what it changed, or how it ended.
func setupWords(what string) func(Line) string {
	return func(l Line) string {
		switch l.Result {
		case ResultOK:
			if len(l.Changed) == 0 {
				return what + " applied, nothing to change"
			}
			return what + " applied: " + listWords(l)
		case ResultRefused:
			return what + " refused before anything changed"
		case ResultBusy:
			return what + " not applied: another setup held the setup lock"
		}
		if len(l.Changed) == 0 {
			return what + " failed"
		}
		return what + " failed, after it changed " + listWords(l)
	}
}

// gcWords are --gc's: what it removed (Changed, counted by kind) and the bytes it freed, what
// it left, or how it ended and what it removed before.
func gcWords(l Line) string {
	const s = "the server's clean-up"
	if l.Phase == PhaseStart {
		return s + " started"
	}
	removed := ", nothing removed"
	if len(l.Changed) > 0 || l.More > 0 {
		removed = ", after it removed " + listWords(l) + freedWords(l)
	}
	switch l.Result {
	case ResultOK:
		w := s + " removed nothing"
		if len(l.Changed) > 0 || l.More > 0 {
			w = s + " removed " + listWords(l) + freedWords(l)
		}
		switch {
		case l.Left == 1:
			w += "; 1 thing stays, for the next --gc"
		case l.Left > 1:
			w += fmt.Sprintf("; %d things stay, for the next --gc", l.Left)
		}
		return w
	case ResultCancelled:
		return s + " cancelled before anything was removed"
	case ResultCut:
		return s + " was cut off" + removed
	}
	return s + " failed" + exitWords(l) + removed
}

// freedWords are the bytes a --gc freed (Freed), "" for none counted.
func freedWords(l Line) string {
	if l.Freed <= 0 {
		return ""
	}
	return " (" + report.Bytes(l.Freed) + ")"
}

// projectUserWords are a project user's add, removal and destroy: who, by its project (For), and
// how it ended, what went before a failure or a cut (Changed: a removal's parts, a destroy's
// steps), and where a cut leaves it.
func projectUserWords(l Line) string {
	who := forWords(l)
	doing, done, cut := "adding "+who, who+" added", "the add run again redoes every step"
	// A destroy's steps are nouns (after the removal, the names), a removal's parts not: a
	// destroy cut in its removal holds that removal's parts.
	went := ", after "
	if len(l.Changed) > 0 && IsPart(l.Changed[0]) {
		went = ", with "
	}
	switch l.Kind {
	case KindProjectUserRemove:
		doing, done = "removing "+who, who+" removed: its keys dropped, its processes ended"
		cut = "the removal run again finishes it, as does the next edit or listing of the user's keys; the removal's marks hold the user until then"
		went = ", with "
	case KindProjectUserDestroy:
		doing, done = "destroying "+who, who+" destroyed, with all it held"
		cut = "the destroy run again goes on from what is left; the destroy's mark holds the user until then"
	}
	if l.Phase == PhaseStart {
		return doing + " started"
	}
	after := ", nothing changed"
	if len(l.Changed) > 0 || l.More > 0 {
		after = went + namesWords(userParts(l.Changed), l.More)
	} else if l.Kind == KindProjectUserAdd && l.Step != "" {
		// An add learns no list: a step is past its first change.
		after = ""
	}
	switch l.Result {
	case ResultOK:
		return done
	case ResultRefused:
		return doing + " refused before anything changed"
	case ResultCancelled:
		return doing + " cancelled before anything changed"
	case ResultBusy:
		return doing + " gave up waiting for a lock, nothing changed"
	case ResultCut:
		if after == ", nothing changed" {
			after = ""
		}
		switch {
		case l.Kind != KindProjectUserAdd && len(l.Changed) > 0 && !MarkHolds(l.Kind, l.Changed):
			// Its marks went: nothing holds the user, and nothing is left for a run again.
			return doing + " was cut off" + after
		case len(l.Changed) == 0 && l.More == 0:
			// Its marks are claimed only once they are written, its first change.
			cut, _, _ = strings.Cut(cut, "; ")
		}
		return doing + " was cut off" + after + ": " + cut
	}
	return doing + " failed" + exitWords(l) + after
}

// The parts of a project user's removal that went (Line.Changed), a destroy's removal's too
// until that step ends: its marks written, its keys dropped, its processes ended, what the door
// kept for it removed, its marks cleared.
const (
	PartMarks        = "marks"
	PartKeys         = "keys"
	PartProcesses    = "processes"
	PartKept         = "kept"
	PartMarksCleared = "marks-cleared"
)

// StepMarkGone is a destroy's last step (Line.Changed), which removes its mark, written into
// its record as the mark goes.
const StepMarkGone = "the entry and the mark"

// MarkHolds is whether a project user's removal or destroy (kind) whose changed is changed
// left a mark holding the user: from its first change, its marks (PartMarks, or the ones a
// removal asked again finds), until its record learns they went (PartMarksCleared, a destroy's
// StepMarkGone).
func MarkHolds(kind string, changed []string) bool {
	gone := PartMarksCleared
	if kind == KindProjectUserDestroy {
		gone = StepMarkGone
	}
	return len(changed) > 0 && !slices.Contains(changed, gone)
}

// IsPart is whether a Line.Changed entry is a removal's part (PartMarks and the others), not a
// destroy's step.
func IsPart(c string) bool {
	return slices.Contains([]string{PartMarks, PartKeys, PartProcesses, PartKept, PartMarksCleared}, c)
}

// userParts are a removal's parts in words (PartKeys and the others); a destroy's steps are
// their words already.
func userParts(changed []string) []string {
	words := map[string]string{PartMarks: "its marks written", PartMarksCleared: "its marks cleared", PartKeys: "its keys dropped", PartProcesses: "its processes ended", PartKept: "what the door kept for it removed"}
	out := make([]string, len(changed))
	for i, c := range changed {
		out[i] = cmp.Or(words[c], c)
	}
	return out
}

// composeWords are a compose word's: its verb, its services, and where it was pointed elsewhere.
func composeWords(l Line) string {
	w := "compose " + l.Verb
	if l.Verb == "" {
		w = "a compose command"
	}
	w += " ran"
	if s := servicesWords(l); s != "" {
		w += " on " + s
	}
	if len(l.Redirected) > 0 {
		w += ", pointed elsewhere by " + strings.Join(l.Redirected, ", ")
	}
	return w
}

// servicesWords are the services a line names, its Service or its Changed with how many more.
func servicesWords(l Line) string {
	if l.Service != "" {
		return l.Service
	}
	return serviceList(l.Changed, l.More)
}

// shellWords are a --shell's: interactive, a command run (never named), or through the project's
// own shell capability (no service).
func shellWords(l Line) string {
	on := ""
	if l.Service != "" {
		on = " on " + l.Service
	}
	if l.Interactive {
		return "an interactive shell opened" + on
	}
	if l.Service == "" {
		return "a shell opened through the project's shell capability"
	}
	return "a command ran" + on + " through --shell"
}

// varsWords are a --vars edit's: the names it changed (set, or removed), and those it was asked
// and left as they were, never a value.
func varsWords(l Line) string {
	s, done, as := "setting variables", "variables set: ", " left as it was"
	if l.Kind == KindVarsUnset {
		s, done, as = "removing variables", "variables removed: ", " not there"
	}
	switch l.Result {
	case ResultOK:
		same := ""
		if len(l.Same) > 0 || l.SameMore > 0 {
			same = namesWords(l.Same, l.SameMore) + as
		}
		switch {
		case len(l.Changed) > 0 && same != "":
			return done + listWords(l) + "; " + same
		case len(l.Changed) > 0:
			return done + listWords(l)
		case same != "":
			return "nothing changed: " + same
		}
		return "nothing changed"
	case ResultRefused:
		return s + " refused before anything changed"
	case ResultCancelled:
		return s + " cancelled before anything changed"
	case ResultBusy:
		return s + " gave up waiting for a lock, nothing changed"
	}
	return s + " failed" + exitWords(l) + ", nothing changed"
}

// keyWords are an SSH key's line: the key by its fingerprint and comment, or a line that holds
// no key by its id, whether it is restricted, and whose it is.
func keyWords(l Line) string {
	w := "key " + l.Key
	if l.Key == "" && l.KeysLine != "" {
		w = "line " + l.KeysLine
	}
	if l.Comment != "" {
		w += " (" + l.Comment + ")"
	}
	if l.Kind == KindSSHKeyAdded {
		w += " authorized"
	} else {
		w += " removed"
	}
	if l.For != "" {
		w += " for " + forWords(l)
	}
	if l.Restricted {
		w += ", restricted"
	}
	if l.Result != "" && l.Result != ResultOK {
		w += ": " + l.Result + exitWords(l)
	}
	return w
}

// forWords names the project user of l.For.
func forWords(l Line) string {
	if l.For == "" {
		return "a project user"
	}
	return "project " + l.For + "'s user"
}

// MaxComment caps an SSH key's comment in a line, in bytes.
const MaxComment = 100

// readWords are a read's: what it printed, and whether values were shown unmasked.
func readWords(l Line) string {
	var w string
	switch l.What {
	case ReadVars:
		w = "the variables files read"
		if l.Env != "" && strings.HasSuffix(l.Env, "/") {
			w = "the level's variables file read"
		}
	case ReadInherit:
		w = "the variables read for " + other(l.Child) + "'s inherit"
		if l.Child == "" {
			w = "the variables read for a child's inherit"
		}
	case ReadEnv:
		w = "the environment's variables printed"
	case ReadTrace:
		w = "the variables' definitions printed"
	case ReadCapability:
		w = "the env capability's variables printed"
	case ReadDebug:
		w = "the variables' definitions printed by --debug env"
	case ReadLabels:
		w = "the release's imported values printed by --debug labels"
	case ReadImports:
		w = "the imported values of the host's projects printed by --debug imports"
	case ReadConfig:
		w = "compose's resolved config printed"
	default:
		w = "the environment's values read"
	}
	if l.Shown {
		return w + ", values shown"
	}
	return w
}

// destroyWords are the words of a destroy's start and end: the environment is the line's own.
func destroyWords(l Line) string {
	const s = "the destroy"
	if l.Phase == PhaseStart {
		return s + " started"
	}
	switch l.Result {
	case ResultOK:
		if l.At == AtMadeAgain {
			return "the environment destroyed, then made again while the destroy ran, which keeps its uid"
		}
		return "the environment destroyed"
	case ResultRefused:
		return s + " refused before anything changed"
	case ResultCancelled:
		return s + " cancelled before anything changed" + exitWords(l)
	case ResultBusy:
		return s + " gave up waiting for a lock, nothing changed"
	case ResultCut:
		return CutWords(l)
	}
	// Every phase past its gate is a step: a failure with none came before it, nothing taken
	// down; past it, what it took down may be gone, never "nothing changed".
	switch l.Step {
	case "":
		return s + " failed" + exitWords(l) + " before it took anything down: nothing changed"
	case "uid":
		return s + " failed" + exitWords(l) + ": the environment is gone, its uid perhaps not freed, and --destroy again frees it"
	}
	return s + " failed" + exitWords(l) + ": what it took down may be gone, and --destroy again removes the rest"
}

// dataSubject names a data operation l in words, and how it says it went through: the export
// or the import of a service's data, resolving an import, a snapshot taken, a release
// snapshot's tars, a snapshot exported or imported.
func dataSubject(l Line) (s, done string) {
	of := func(id string) string {
		if id == "" {
			return ""
		}
		return " of " + id
	}
	service := nameOr(l.Service, "a service")
	switch l.Kind {
	case KindExport:
		return "the export of " + service + "'s data", service + "'s data exported"
	case KindImport:
		return "the import of " + service + "'s data", service + "'s data imported"
	case KindImportResolved:
		return "resolving the import of " + service, "the import of " + service + " resolved: its data accepted as it is"
	case KindSnapshot:
		if l.Snapshot == "" {
			return "the snapshot" + of(l.Release), "a snapshot" + of(l.Release) + " taken"
		}
		return "snapshot " + l.Snapshot + of(l.Release), "snapshot " + l.Snapshot + of(l.Release) + " taken"
	case KindReleaseSnapshot:
		s = named("release snapshot", l.Snapshot) + of(l.Release) + ": its tars"
		return s, s + " done"
	case KindSnapshotExport:
		return "the export of " + named("snapshot", l.Snapshot), named("snapshot", l.Snapshot) + " exported"
	case KindSnapshotImport:
		if l.Snapshot == "" {
			return "the import of a snapshot", "a snapshot imported"
		}
		return "the import of a snapshot", "a snapshot imported as " + l.Snapshot
	}
	return l.Kind, l.Kind + " done"
}

// dataWords are the words of a data operation's start and end (dataSubject).
func dataWords(l Line) string {
	s, done := dataSubject(l)
	if l.Phase == PhaseStart {
		if l.Kind == KindSnapshot {
			// Its id comes once it holds the locks: a snapshot starts unnamed.
			s = strings.Replace(s, "the snapshot", "a snapshot", 1)
		}
		return s + " started"
	}
	switch l.Result {
	case ResultOK:
		return done
	case ResultLiveServicesDown:
		return done + ", but " + downWords(l) + " did not start again" + exitWords(l)
	case ResultRefused:
		return s + " refused before anything changed"
	case ResultCancelled:
		if l.Kind == KindImport || l.Kind == KindImportResolved {
			// Cancelled only before its first write: past it, an interrupt fails it.
			return s + " cancelled before anything changed" + exitWords(l)
		}
		return s + " cancelled" + exitWords(l)
	case ResultBusy:
		return s + " gave up waiting for a lock, nothing changed"
	case ResultCut:
		return CutWords(l)
	}
	w := s + " failed" + exitWords(l)
	if len(l.Down) > 0 {
		// What it stopped and could not start again.
		w += ", " + downWords(l) + " did not start again"
	}
	return w
}

// removalWords are the words of a removal of snapshots or releases: the ids asked for on its
// start (Changed), the ids removed on its end (removedWords).
func removalWords(l Line) string {
	what := removalOf(l)
	if l.Phase == PhaseStart {
		if len(l.Changed) == 0 && l.More == 0 {
			return "removing " + what
		}
		return "removing " + what + " " + listWords(l)
	}
	removed := removedWords(l)
	switch l.Result {
	case ResultOK:
		switch {
		case len(l.Changed) == 0 && l.More == 0:
			return "no " + what + " removed: those asked were gone already"
		case len(l.Changed) == 0:
			// Its ids all dropped (a claim's off their form), counted alone.
			return fmt.Sprintf("%d %s removed", l.More, what)
		}
		return what + " " + listWords(l) + " removed"
	case ResultRefused:
		return "removing " + what + " refused" + removed
	case ResultCancelled:
		return "removing " + what + " cancelled" + exitWords(l) + removed
	case ResultBusy:
		return "removing " + what + " gave up waiting for a lock" + removed
	case ResultCut:
		return CutWords(l)
	}
	return "removing " + what + " failed" + exitWords(l) + removed
}

// leftoverWords is what a leftover note's level held (its changed), in words, "" for nothing.
func leftoverWords(l Line) string {
	var w []string
	for _, c := range l.Changed {
		switch c {
		case LeftoverEnv:
			w = append(w, "its .env")
		case LeftoverImages:
			w = append(w, "its list of images left for a later pruning")
		}
	}
	return strings.Join(w, " and ")
}

// openRemovalWords are the words of an open removal shown from its record, which holds the ids
// that went so far (RecordOf), none at first.
func openRemovalWords(l Line) string {
	if len(l.Changed) == 0 {
		return "removing " + removalOf(l) + ", nothing removed yet"
	}
	return "removing " + removalOf(l) + ", " + listWords(l) + " removed so far"
}

// removalOf is what a removal l removes, in words: snapshots, or releases.
func removalOf(l Line) string {
	if l.Kind == KindReleasesRemove {
		return "releases"
	}
	return "snapshots"
}

// IsRemoval is whether kind removes what its start names (its Changed), its record then holding
// what went (RecordOf).
func IsRemoval(kind string) bool { return kind == KindSnapshotRemove || kind == KindReleasesRemove }

// RecordOf is the record of an operation whose start is l: its fields, but a removal's list
// (IsRemoval), the ids that went, none at its start, so its end, a cut's included, names what
// went and never what was asked.
func RecordOf(l Line) Line {
	if IsRemoval(l.Kind) {
		l.Changed, l.More = nil, 0
	}
	return l
}

// removedWords is what a removal's end l removed (its Changed, the ids that went), in words after
// how it ended, every end's the same, its cut's included.
func removedWords(l Line) string {
	if len(l.Changed) > 0 {
		return ", after it removed " + listWords(l)
	}
	return ", nothing removed"
}

// other is a sync's other side as a line names it, "its parent" or "the child" where it has
// none.
func other(address string) string {
	if address == "" {
		return "its parent"
	}
	return address
}

// markWords is what a mark (l.Mark) says of the data, from what it is from: a parent's address,
// an imported service, a restored snapshot.
func markWords(l Line) string {
	switch l.Mark {
	case MarkCopy:
		return "the copy from " + other(l.Parent) + " did not complete"
	case MarkSettled:
		return "the sync from " + other(l.Parent) + " was cut off before it decided"
	case MarkFinish:
		return "the copy from " + other(l.Parent) + " completed, but its finish failed"
	case MarkImport:
		return "the import of " + nameOr(l.Service, "a service") + " did not complete"
	case MarkRestore:
		return "the restore of " + named("snapshot", l.Snapshot) + " did not complete"
	}
	return "the data did not complete"
}

// syncWords are the words of a sync's operations: its holder's on the child (sync, reset), from
// its parent, and its push's on the parent, to its child.
func syncWords(l Line) string {
	s, done := "the sync from "+other(l.Parent), "data synced from "+other(l.Parent)
	switch l.Kind {
	case KindReset:
		s, done = "the reset from "+other(l.Parent), "started over from "+other(l.Parent)+"'s data"
	case KindPush:
		child := l.Child
		if child == "" {
			child = "the child"
		}
		s, done = "the copy to "+child, "data copied to "+child
	}
	if l.Phase == PhaseStart {
		return s + " started"
	}
	switch l.Result {
	case ResultOK:
		return done
	case ResultLiveServicesDown:
		return done + ", but " + downWords(l) + " did not start again" + exitWords(l)
	case ResultLiveStepFailed:
		w := done + ", then its run step failed"
		if l.Step != "" {
			w = done + ", then its " + l.Step + " step failed"
		}
		if l.Exit != nil {
			w += fmt.Sprintf(" (exit %d)", *l.Exit)
		}
		return w
	case ResultRefused:
		return s + " refused before anything changed"
	case ResultCancelled:
		return s + " cancelled before anything was copied" + exitWords(l)
	case ResultBusy:
		return s + " gave up waiting for a lock, nothing changed"
	case ResultCut:
		return CutWords(l)
	}
	w := s + " failed" + exitWords(l)
	if len(l.Down) > 0 {
		// A restore that failed before or after its copy, what it stopped still down.
		w += ", " + downWords(l) + " did not start again"
	}
	return w
}

// subject names an operation's line in words, from its kind and fields: release <id>, the
// rollback to <id>, the restore of snapshot <id> as <id>, the restore of snapshot <id>'s data,
// the reload of <id>.
func subject(l Line) string {
	with := func(w, sep, id string) string {
		if id == "" {
			return w
		}
		return w + sep + id
	}
	switch l.Kind {
	case KindRollback:
		return with("the rollback", " to ", l.Release)
	case KindRestore:
		return with(with("the restore", " of snapshot ", l.Snapshot), " as ", l.Release)
	case KindRestoreData:
		return with("the restore", " of snapshot ", l.Snapshot) + map[bool]string{true: "'s data", false: " of data"}[l.Snapshot != ""]
	case KindReload:
		return with("the reload", " of ", l.Release)
	}
	if l.Release == "" {
		return "a release"
	}
	return "release " + l.Release
}

// syncSubject names a sync's operation in a cut's words: the sync or the reset from its parent,
// the copy to its child.
func syncSubject(l Line) string {
	switch l.Kind {
	case KindReset:
		return "the reset from " + other(l.Parent)
	case KindPush:
		if l.Child == "" {
			return "the copy to the child"
		}
		return "the copy to " + l.Child
	}
	return "the sync from " + other(l.Parent)
}

// exitWords is an end's step and exit in words, " (its run step, exit 1)", "" with neither.
func exitWords(l Line) string {
	var w []string
	if l.Step != "" {
		w = append(w, "its "+l.Step+" step")
	}
	if x := stepExit(l); x != nil {
		w = append(w, fmt.Sprintf("exit %d", *x))
	}
	if len(w) == 0 {
		return ""
	}
	return " (" + strings.Join(w, ", ") + ")"
}

// stepExit is the exit l's words say: the step's own where it has one (StepExit), else the
// operator's (Exit), never a code the step did not exit with read as its.
func stepExit(l Line) *int {
	if l.Step != "" && l.StepExit != nil {
		return l.StepExit
	}
	return l.Exit
}

// wentThrough is how an operation of l's kind that went through says so.
func wentThrough(l Line) string {
	switch l.Kind {
	case KindRelease, KindRestore:
		return " went live"
	case KindRollback:
		return " went through"
	}
	return " done"
}

// operationWords are the words of an operation's start and end, for every kind of one.
func operationWords(l Line) string {
	s := subject(l)
	if l.Phase == PhaseStart {
		if l.Parent != "" {
			// A release that syncs: its sync is its own.
			return s + " started, with a sync from " + l.Parent
		}
		return s + " started"
	}
	switch l.Result {
	case ResultOK:
		return s + wentThrough(l)
	case ResultLiveServicesDown:
		return s + wentThrough(l) + ", but " + downWords(l) + " did not start again" + exitWords(l)
	case ResultRefused:
		return s + " refused before anything changed"
	case ResultCancelled:
		return s + " cancelled before anything live changed" + exitWords(l)
	case ResultBusy:
		return s + " gave up waiting for a lock, nothing changed"
	case ResultCut:
		return CutWords(l)
	case ResultLiveStepFailed:
		w := s + " went live, then a step failed"
		if l.Step != "" {
			w = s + " went live, then its " + l.Step + " step failed"
		}
		if x := stepExit(l); x != nil {
			w += fmt.Sprintf(" (exit %d)", *x)
		}
		return w
	case ResultRolledBack:
		return s + " did not stay live" + exitWords(l) + ": " + nameOr(l.Prev, "the previous release") + " is live again"
	case ResultRolledBackDown:
		return s + " did not stay live" + exitWords(l) + ": " + nameOr(l.Prev, "the previous release") + " is current again, but its services may be down"
	case ResultNoneLive:
		return s + " did not stay live" + exitWords(l) + ": nothing is current"
	}
	if l.Kind == KindReload {
		// Past its target's variables, a reload has changed the environment: never "nothing
		// changed", as an activation's failure is.
		return s + " failed" + exitWords(l) + ": the release stays live"
	}
	return s + " failed" + exitWords(l)
}

// CutWords is a cut operation l in words, by where it was (l.At), the words --status says a cut
// activation in too (remote.Activating.Cut).
func CutWords(l Line) string {
	switch l.Kind {
	case KindSync, KindReset, KindPush:
		return syncCutWords(l)
	case KindExport, KindImport, KindImportResolved, KindSnapshot, KindReleaseSnapshot, KindSnapshotRemove, KindSnapshotExport, KindSnapshotImport:
		return dataCutWords(l)
	case KindReleasesRemove:
		return "removing releases was cut off" + removedWords(l)
	case KindDestroy:
		return destroyCutWords(l)
	}
	s := subject(l)
	switch l.At {
	case AtSwitch:
		return s + " was cut off past its switch: its run step may not have run"
	case AtRestart:
		return "the restart of " + nameOr(l.Prev, "the previous release") + " after " + nameOr(l.Release, "a release") + " failed was cut off: its run step may not have run"
	case AtLive:
		return s + " was cut off once live: what follows its switch (its after steps, the prune) may not have run"
	case AtDown:
		return s + " failed past its switch and was cut off taking it down: nothing is current"
	case AtData:
		if l.Kind == KindRestore || l.Kind == KindRestoreData {
			return s + " was cut off in its data: nothing runs on it until a restore completes"
		}
		return s + " was cut off in its sync: nothing runs on it until a sync completes"
	case AtStopped:
		if l.Kind == KindRestoreData {
			return stoppedWords(s+" was cut off", l)
		}
		return stoppedWords(s+" was cut off before its switch,", l)
	case AtBefore:
		return s + " was cut off before its switch: nothing live changed"
	}
	return s + " was cut off"
}

// syncCutWords is CutWords for a sync's operations: a holder cut in its copy (its data marked),
// a reset in its wipe, either or a push with what it stopped left down, or before anything was
// written.
func syncCutWords(l Line) string {
	s := syncSubject(l)
	switch l.At {
	case AtData:
		return s + " was cut off in its copy: nothing runs on it until a sync completes"
	case AtWipe:
		return s + " was cut off in its wipe: only a reset completes it"
	case AtCopied:
		// Never what the data is: an import or a restore since may have replaced it.
		return s + " was cut off past its copy, before its run step finished"
	case AtStopped:
		return stoppedWords(s+" was cut off", l)
	case AtBefore:
		if l.Kind == KindPush {
			// The child decides what its copy wrote: a push cut off says only what it left here.
			return s + " was cut off with nothing left stopped: what reached the child, its own end says"
		}
		return s + " was cut off before anything was copied: nothing changed"
	}
	return s + " was cut off"
}

// dataCutWords is CutWords for the data's operations: what it stopped left down, an import cut
// in its write (its mark), a snapshot cut in its tars or once in place, or before anything
// changed.
func dataCutWords(l Line) string {
	s, _ := dataSubject(l)
	switch l.Kind {
	case KindReleaseSnapshot:
		s = named("release snapshot", l.Snapshot)
		if l.Release != "" {
			s += " of " + l.Release
		}
	case KindSnapshotRemove:
		// Its Changed on its end is what went, never what was asked.
		return "removing snapshots was cut off" + removedWords(l)
	}
	switch l.At {
	case AtStopped:
		return stoppedWords(s+" was cut off", l)
	case AtData:
		return s + " was cut off in its write: nothing runs on it until an import of " + nameOr(l.Service, "its service") + " completes"
	case AtTars:
		return s + " was cut off in its tars: the next snapshot here finishes or removes it"
	case AtTaken:
		return s + " was cut off once taken: its pruning may not have run"
	case AtBefore:
		switch l.Kind {
		case KindExport:
			return s + " was cut off with nothing left stopped: nothing changed"
		case KindImport:
			return s + " was cut off before its first write: nothing changed"
		}
		return s + " was cut off before it stopped anything: nothing changed"
	}
	return s + " was cut off"
}

// destroyCutWords is CutWords for a destroy, by its own progress: cut off before it took anything
// down (before its gate, or with no environment before it removed what was left of one), before the environment's directory went, while it removed it (what was left of it still
// moved aside, or not), once it went, or with no place. None offers a --destroy: the
// environment may be there again, made by a release since, which it would remove.
func destroyCutWords(l Line) string {
	const s = "the destroy was cut off"
	switch l.At {
	case AtDestroying:
		return s + " before the environment's directory went: what it took down, its containers, volumes and images, may be gone"
	case AtRemoving:
		return s + " while it removed the environment's directory: what it took down may be gone, its directory perhaps with it"
	case AtMovedAside:
		return s + " while it removed the environment's directory: what is left of it stays moved aside, beside where the directory was"
	case AtRemoved:
		return s + " once the environment was removed: its uid's claim may be left"
	case AtBefore:
		return s + " before it took anything down: nothing changed"
	}
	return s
}

// stoppedWords is a cut l that left what it stopped down in words, after cut, its subject and
// how it was cut: under a mark (l.Mark), through which no settle starts it, the mark keeps it
// down; else the next lock-taker starts it.
func stoppedWords(cut string, l Line) string {
	if l.Mark != "" {
		return cut + " with what it stopped down: the data's mark keeps it down"
	}
	return cut + " with what it stopped down: the next release, sync, import or snapshot here starts it"
}

// listWords is l's Changed in words, with how many more.
func listWords(l Line) string {
	return namesWords(l.Changed, l.More)
}

// namesWords is a capped list in words (capList): its names, then how many more; only the count
// where Encode dropped them all.
func namesWords(names []string, more int) string {
	w := strings.Join(names, ", ")
	switch {
	case more > 0 && w == "":
		return fmt.Sprintf("%d", more)
	case more > 0:
		w += fmt.Sprintf(" and %d more", more)
	}
	return w
}

// KindOf is the registry's kind by its name.
func KindOf(name string) (Kind, bool) {
	i := slices.IndexFunc(Kinds, func(k Kind) bool { return k.Name == name })
	if i < 0 {
		return Kind{}, false
	}
	return Kinds[i], true
}

// Encode is l as one line of the log, its Msg from its kind's words and its time now when it
// has none, at most max bytes with its newline: a longer one has its Msg cut first, said in it,
// then its lists counted, what was left as it was (Same) before what changed (Changed), then
// the rest it can do without dropped (shrink), down to t, kind, phase, result, op, env, user,
// as, project and claim, which a door's line (MaxDoorLine, its Env within MaxDoorEnv) always
// fits in: a caller choosing a field's length never unwrites its line. A kind not in the
// registry is an error: a line of devopsy's own is always one.
func Encode(l Line, now time.Time, max int) ([]byte, error) {
	k, ok := KindOf(l.Kind)
	if !ok {
		return nil, fmt.Errorf("activity: no kind %q", l.Kind)
	}
	if l.T == "" {
		l.T = Time(now)
	}
	l.Msg = k.Words(l) + codeWords(l) + countWords(l)
	b, err := json.Marshal(l)
	if err != nil {
		return nil, err
	}
	for len(b)+1 > max {
		if !shrink(&l) {
			return nil, errTooLong(l, len(b)+1, max)
		}
		if b, err = json.Marshal(l); err != nil {
			return nil, err
		}
	}
	return append(b, '\n'), nil
}

// codeWords is the message for the admin an operation said (Code), after its words: an
// admin-code note's words say it already.
func codeWords(l Line) string {
	if l.Code == "" || l.Kind == KindAdminCode {
		return ""
	}
	return "; it said " + l.Code
}

// countWords is what a counted line's count adds to its words (AppendCounted): how many more of
// its key ran in its hour, the hour and the last one's time left to its fields (Hour, Last), so
// that a reader says them in its own zone (CountTimes).
func countWords(l Line) string {
	if l.Count == 0 {
		return ""
	}
	return fmt.Sprintf(", %d more", l.Count)
}

// CountTimes is what a counted line's times add to its words where it is shown, in loc: its
// hour's span and its last one's time; "" for a line with no count, or with an hour that does
// not parse.
func CountTimes(l Line, loc *time.Location) string {
	if l.Count == 0 {
		return ""
	}
	h, err := time.Parse(HourFormat, l.Hour)
	if err != nil {
		return ""
	}
	h = h.In(loc)
	w := " between " + h.Format("15:04") + " and " + h.Add(time.Hour).Format("15:04")
	if last, err := time.Parse(TimeFormat, l.Last); err == nil {
		w += ", the last at " + last.In(loc).Format("15:04")
	}
	return w
}

// cutWords is a line's Msg once cut to fit.
const cutWords = "(its words cut: the line was too long)"

// MaxLine is a line's cap, its newline included: the smallest page's size, no more
// (TestLinesFitAPage). A write is cut only between two pages of the file, so the write after a
// cut starts on a page and either fits in it whole or holds a newline: no two pieces of cut
// lines are ever joined with no newline between them, which the reader's fix (parseLogLine) and
// its 64 KiB a line (lineReader) rely on.
const MaxLine = 4096
