package activity

import (
	"errors"
	"slices"
	"strings"
)

// A claim is a line a project user's devopsy asked the door to write (--door activity): history
// for honest use, never evidence, since a project user runs any program as itself. The door
// builds it anew, field by field from the one asked (Claimed), each field its kind may carry
// (Kind.Asked) and in its form (Forms); its own fields (t, user, as, project, claim, msg) are
// never taken from the ask.

// claimFields are what every asked line may carry beside its kind's own: the invocation's id,
// its environment, its process, and the session's claims. Its boot is the door's (DoorClaim).
var claimFields = []string{"op", "env", "pid", "by", "run", "from"}

// The fields of the kinds a project user's devopsy may ask: an operation's start and end, a
// note's, an edit's one line, what devopsy ran.
var (
	opFields = []string{"result", "step", "exit", "step_exit", "at", "release", "snapshot", "service", "parent", "child",
		"prev", "down", "downmore", "changed", "more", "took", "mark", "v", "code"}
	editFields = []string{"result", "exit", "parent", "changed", "more", "same", "same_more"}
	execFields = []string{"release", "tty"}
)

// askedFields are the fields an asked line of each kind may carry, beside claimFields: a kind
// with none here is never asked (NeverAsked).
var askedFields = map[string][]string{
	KindRelease: opFields, KindRollback: opFields, KindRestore: opFields, KindRestoreData: opFields, KindReload: opFields,
	KindSync: opFields, KindReset: opFields, KindPush: opFields,
	KindExport: opFields, KindImport: opFields, KindImportResolved: opFields, KindSnapshot: opFields,
	KindReleaseSnapshot: opFields, KindSnapshotRemove: opFields, KindSnapshotExport: opFields, KindSnapshotImport: opFields,
	KindDestroy: opFields, KindReleasesRemove: opFields,
	KindUpload:           {"release", "commit", "branch", "dirty", "mode"},
	KindSwitch:           {"release"},
	KindRole:             {"role", "release"},
	KindPrune:            {"release", "exit"},
	KindLeftDown:         {"release", "down", "downmore"},
	KindMarked:           {"mark", "parent", "service", "snapshot", "release"},
	KindCleared:          {"mark", "parent", "service", "snapshot", "release"},
	KindStartedAgain:     {"changed", "more", "snapshot"},
	KindWriterEnded:      {"service"},
	KindSnapshotFinished: {"snapshot"},
	KindSnapshotDropped:  {"snapshot"},
	KindSnapshotPruned:   {"snapshot", "release"},
	KindPruned:           {"changed", "more"},
	KindFetchRecovered:   {"release"},
	KindMovedRemoved:     {},
	KindLeftoverRemoved:  {"changed", "more"},
	KindLeftoverEmptied:  {"changed", "more"},
	KindInherit:          editFields,
	KindVarsSet:          editFields,
	KindVarsUnset:        editFields,
	KindLockGaveUp:       {"lock", "asked", "held"},
	KindAdminCode:        {"code"},
	KindRead:             {"release", "what", "shown", "child"},
	KindCommand:          append(slices.Clone(execFields), "command"),
	KindCapability:       append(slices.Clone(execFields), "command"),
	KindShellHost:        execFields,
	KindForward:          append(slices.Clone(execFields), "service", "port"),
	KindDestroyInPlace:   execFields,
}

// NeverAsked are the kinds a project user's devopsy never asks: the server's own, the keys',
// the door's own, and what the door's own lines stand for (a compose word, a shell).
var NeverAsked = []string{KindServerSetup, KindUpgrade, KindShutdown, KindBoot, KindGC, KindProjectUserAdd,
	KindProjectUserRemove, KindProjectUserDestroy, KindProjectUsersSetup, KindReboot, KindRebooted, KindStillUp,
	KindSSHKeyAdded, KindSSHKeyRemoved, KindProjectUserEnded, KindCompose, KindShell,
	KindDoorRequest, KindImageFetch, KindSyncKeyAdded, KindDoorRefused, KindNotWritten}

// claimLocks are the locks a project user's devopsy waits on itself, the only ones a claim names:
// its environments' release, snapshot and sync locks and its own image lock. The others are the
// deploy user's or the door's, whose waits the door says.
var claimLocks = []string{LockRelease, LockSnapshot, LockSync, LockImages}

// levelKinds are the kinds whose env may be a level's (<project>/[<instance>/]): a --vars
// edit's, a read of a level's variables, a level left with no environment, a wait given up on a
// level's lock.
var levelKinds = []string{KindVarsSet, KindVarsUnset, KindRead, KindLeftoverRemoved, KindLeftoverEmptied, KindLockGaveUp, KindAdminCode}

func init() {
	for i, k := range Kinds {
		if f, ok := askedFields[k.Name]; ok {
			Kinds[i].Asked = slices.Concat(claimFields, f)
		}
	}
}

// ErrNotClaimable is Claimed's error for an ask the door refuses whole: a kind no project user
// asks, a phase not its kind's, an end's result that is none, an environment not the caller's,
// a wait given up on a lock it never waits on.
var ErrNotClaimable = errors.New("not a line a project user's devopsy asks for")

// Claimed is the line the door writes for ask, a project user's of project (its name): built anew
// from the fields ask's kind may carry (Kind.Asked), each in its form (Forms), anything else
// dropped, the line still written; refused whole (ErrNotClaimable) where it would be another's
// or another kind's line. Its env is under project, its project's level where ask names none;
// its parent and child keep only [<instance>/]<environment>, the other server's log having its
// side; a wait given up only on a lock it waits on itself (claimLocks). Claim is set; t, user, as, project and msg are the door's to set, and the pid its to
// check against its process (/proc): Claimed touches nothing.
func Claimed(ask Line, project string) (Line, error) {
	k, ok := KindOf(ask.Kind)
	if !ok || k.Asked == nil || !nameForm.MatchString(project) {
		return Line{}, ErrNotClaimable
	}
	switch {
	case k.Phase == PhaseStart && ask.Phase != PhaseStart && ask.Phase != PhaseEnd,
		k.Phase != PhaseStart && ask.Phase != k.Phase,
		ask.Phase == PhaseEnd && !slices.Contains(Results, ask.Result):
		return Line{}, ErrNotClaimable
	}
	// A wait given up names its lock, one the project user's devopsy waits on itself, as Go's own
	// writer writes no line for a lock that is none (gaveUpLine).
	if k.Name == KindLockGaveUp && !slices.Contains(claimLocks, ask.Lock) {
		return Line{}, ErrNotClaimable
	}
	env, ok := claimedEnv(ask.Env, project, slices.Contains(levelKinds, k.Name))
	if !ok {
		return Line{}, ErrNotClaimable
	}
	l := Line{Kind: k.Name, Phase: ask.Phase, Claim: true}
	src, dst := fieldsOf(&ask), fieldsOf(&l)
	for _, name := range k.Asked {
		dst[name].Set(src[name])
	}
	l.Env = env
	if l.Parent != "" {
		l.Parent = claimedSide(l.Parent)
	}
	if l.Child != "" {
		l.Child = claimedSide(l.Child)
	}
	if l.Phase == PhaseStart {
		l.Result, l.Step, l.Exit, l.StepExit, l.At, l.Took = "", "", nil, nil, "", nil
	}
	return Formed(l), nil
}

// DoorClaim is l, a line Claimed built, with the door's own fields set, as the door writes it and
// as the admin's --activity takes a project user's open record: its login (user), the project
// user and its tenant's id (who), boot its caller's (the door's own, a record's own), its env as
// a door line holds it (DoorEnv), marked a claim. Its t is the site's (the door's write, a
// record's own) and its pid the site's to check against its process; one builder, so a claim the
// door wrote and its record read later pair by their key.
func DoorClaim(l Line, who DoorWho, user, boot string) Line {
	l.User, l.As, l.Project, l.Boot, l.Claim = user, who.As, who.Project, boot, true
	l.Env = DoorEnv(l.Env)
	return l
}

// claimedEnv is an asked env under project: its own, a level's where level, project's level for
// none; false for one of another project's, or not of the form.
func claimedEnv(env, project string, level bool) (string, bool) {
	switch {
	case env == "":
		return project + "/", true
	case !EnvForm(env), strings.HasSuffix(env, "/") && !level:
		return "", false
	}
	p, _, _ := strings.Cut(env, "/")
	return env, p == project
}

// claimedSide is an asked parent or child, its server cut off: [<instance>/]<environment>, ""
// where that is not one.
func claimedSide(address string) string {
	if address == "" || !addressForm(address) {
		return ""
	}
	_, env := cutServer(address)
	return env
}
