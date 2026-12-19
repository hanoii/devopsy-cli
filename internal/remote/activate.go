package remote

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// RestoreOptions are a full restore's (RestoreScript): the snapshot it
// restores, by id.
type RestoreOptions struct {
	Snapshot string
	// WithEnv brings the snapshot's shared/.env and inherit.env back
	// (RestoreEnvEnv), By is who restores (the record's).
	WithEnv bool
	By      string
}

// RestoreEnvEnv and RestoreByEnv carry RestoreOptions' WithEnv and By to
// the server's devopsy.
const (
	RestoreEnvEnv = "DEVOPSY_INTERNAL_RESTORE_ENV"
	RestoreByEnv  = "DEVOPSY_INTERNAL_RESTORE_BY"
	// RestoreLookedEnv says the look before a restore's question (RestoreLookScript) looked
	// at everything, which the restore then leaves unsaid.
	RestoreLookedEnv = "DEVOPSY_INTERNAL_RESTORE_LOOKED"
	// RestoreSaidEnv says that look said what it says first, at no cost (the snapshot's
	// source, its env's difference), which the restore then does not say itself
	// (restoreSays).
	RestoreSaidEnv = "DEVOPSY_INTERNAL_RESTORE_SAID"
)

// restoreSays is shell saying, at a restore's start and before any of its steps, what the
// look before its question says first (--snapshot-step restore-look ... env), unless that
// look said it (RestoreSaidEnv): with --yes, or a look that could not start, the restore says
// it before anything stops, a snapshot of the data it replaces included. Never a failure.
func restoreSays(projectName string, withEnv, noCode bool) string {
	return `[ -n "${` + RestoreSaidEnv + `:-}" ] || (cd "$base/current" && ` + devopsyCall(projectName, []string{SnapshotStepFlag, "restore-look"}, false) + ` "$snap" env` + map[bool]string{true: " with-env"}[withEnv] + map[bool]string{true: " no-code"}[noCode] + `) || true
`
}

// activateScript is an activation's script, its steps in order, one SSH session under the
// release lock, whatever its kind (ActivateScript, RollbackScript, RestoreScript): remote before steps in the
// current release; shared/ and the .env levels linked into the release it makes current; its
// checks, each kind its own (checks); its images, built or pulled and bookmarked
// (releaseImages), or restored from their bookmarks; a restore's data; the switch; the run
// step, going back to the previous release when it fails and restarting that one, its images
// first; pruning; remote after steps.
// Nothing before the switch changes what is live.
func activateScript(a *activation) string {
	return a.head() +
		a.pick() +
		a.guards() +
		a.beforeSteps() +
		a.links() +
		a.checks() +
		a.fetch() +
		a.restoreData() +
		a.goLive() +
		a.runStretch() +
		a.failure() +
		a.complete() +
		a.prune() +
		a.afterSteps() +
		leftDownEnd(a.t, a.what()+" went live", a.leftDownExit())
}

// leftDownExit is the script's exit when it went through with services left down.
func (a *activation) leftDownExit() int {
	return byKind(a.kind,
		// Its operator has its local after steps still to run, and exits 1 after them
		// (LiveServicesDownExit).
		forRelease(LiveServicesDownExit),
		// Never reached: nothing a rollback runs leaves services down (it takes no release
		// snapshot and restores no data), so its script never sets act_down.
		forRollback(1),
		// Its operator runs no local step.
		forRestore(1))
}

// leftDownEnd ends a script that went through but whose start of what it stopped failed
// (act_sf, startedStep), or left services down (act_down, act_left_down) with no other result,
// once everything else ran: the failure's end, or live-services-down, said with the way to
// start them, exiting exit. A result already set (a failed run step) stands, the names it
// left down in its end.
func leftDownEnd(t *Target, what string, exit int) string {
	return `if [ -n "$act_sf" ]; then
  exit ` + strconv.Itoa(exit) + `
elif [ -n "$act_down" ] && [ -z "$act_r" ]; then
  act_result ` + activity.ResultLiveServicesDown + `
  devopsy --say error "` + what + `, but $(printf '%s' "$act_down" | sed 's/ *$//; s/ /, /g') did not start again" ` + sayRemedies(report.Fix("", "devopsy @"+HintAddress(t)+" up -d")) + `
  exit ` + strconv.Itoa(exit) + `
fi
`
}

// startedStep is call, a step past the switch that starts what the operation stopped (start-left,
// release-record done, restored), read by its exit, step its name: 0 started all of it
// (act_down emptied), LeftDownExit left some down (act_left_down), and any other exit (its
// devopsy killed, a write that failed) fails the operation in step, said, act_down keeping what
// was down before it, then runs failed: the script goes on to leftDownEnd, never ending ok
// with services down.
func startedStep(t *Target, what, step, call, failed string) string {
	return call + ` && act_down= || { act_sx=$?; act_left_down "$act_sx" || {
  act_result ` + activity.ResultLiveStepFailed + ` ` + step + `; act_sf=1
  devopsy --say error "some of what ` + what + ` stopped may still be down: starting it again failed ($act_sx)" ` + sayRemedies(report.Fix("", "devopsy @"+HintAddress(t)+" up -d")) + ` || true
  ` + failed + `
}; }
`
}

// toBase is every link's way up, from releases/<id>/code/.devopsy to $base,
// so the release root moves with a plain mv.
const toBase = "../../../../"

// activation is what every step of one activation's script reads: its kind, which every site
// that differs by kind answers by (byKind), and each kind's own data, the zero value in
// another kind's.
type activation struct {
	t       *Target
	project string
	kind    activationKind
	// A release's: its id, its steps from the checkout, its sync when it syncs.
	id   string
	p    Phases
	sync *SyncOptions
	// A restore's.
	restore RestoreOptions
}

// releaseSnap says a snapshot of the data this activation replaces is taken, where the
// environment takes release snapshots (internals/snapshots.md).
func (a *activation) releaseSnap() bool {
	return a.t.SnapshotsRelease.Enabled && byKind(a.kind,
		// Of the data the release it replaces ran on, before its own run step changes it.
		forRelease(true),
		// Never: it leaves the data as it is.
		forRollback(false),
		// Of the data it replaces.
		forRestore(true))
}

// undo settles a failed fetch of rel (img undo, images.Set.Undo).
func (a *activation) undo(rel string) string {
	return byKind(a.kind,
		// Its own images are bookmarked, so they go with it, its listing marked as a fetch
		// that never finished.
		forRelease(`img undo `+rel),
		// Nothing bookmarked: the names may hold the live release's images, which would
		// become its target's.
		forRollback(`img undo --rollback `+rel),
		// As a rollback's: its images come from its snapshot's bookmarks, and the names may
		// hold the live release's.
		forRestore(`img undo --rollback `+rel))
}

// undoLocked is undo past the fetch, whose image lock is gone: under the
// lock taken again.
func (a *activation) undoLocked() string {
	return `  if image_lock shared undoing; then
    ` + a.undo(`"$rel"`) + `
    image_unlock
  fi
`
}

// step runs one of the phases' steps.
func (a *activation) step(phase, dir string, args []string, onFail string) string {
	return runningLine(args, phase) + inDir(dir, stepCall(a.project, args), onFail)
}

// inDir runs cmd in dir, onFail when it fails.
func inDir(dir, cmd, onFail string) string {
	return fmt.Sprintf("(cd %s && %s) || %s\n", dir, cmd, onFail)
}

// snapStep is a --snapshot-step in the current release, args as they are.
func (a *activation) snapStep(word string, args ...string) string {
	return "(cd \"$base/current\" && " + devopsyCall(a.project, []string{SnapshotStepFlag, word}, false) + " " + strings.Join(args, " ") + ")"
}

// stepsWord is the word the activation's own steps are read by from its release's config on
// the server (--release-steps <word>).
func (a *activation) stepsWord() string {
	return byKind(a.kind,
		// Never asked: its steps are the checkout's, sent with it.
		forRelease(""),
		// Its rollback:.
		forRollback("rollback"),
		// Its rollback:, else its release:, as a restart's are.
		forRestore("restart"))
}

// steps reads a phase's steps from the release's own config on the server (stepsWord): the
// checkout's may have changed since it was released.
func (a *activation) steps(phase string) string {
	if phase == "check" {
		return checkCall(a.project, []string{"--release-steps", a.stepsWord(), phase})
	}
	return devopsyCall(a.project, []string{"--release-steps", a.stepsWord(), phase}, false)
}

// head is what the whole script relies on, and what an earlier activation cut
// off left: the previous release, a cut rollback.
func (a *activation) head() string {
	// One stream: nothing an activation prints is a result, and on two
	// pipes a line on stdout could reach the log after SwitchMarker on
	// stderr and be cut from it.
	// Its kind is what asked a lock wait its prelude gives up (basePrelude).
	var s string
	s += prelude(a.t, a.kind.word(), false) + "exec 1>&2\n" + NoExit255
	// The activity's start, once the lock is held and before the watcher, which takes the record
	// when it takes the session for gone.
	s += activityHelpers(a.kind.word(), a.t.Path)
	s += byKind(a.kind,
		// Its release, the operator's id, and its parent when it syncs.
		forRelease("act_start --release "+Quote(a.id)+a.syncParent()+"\n"),
		// Its release is picked on the server (pick), set there.
		forRollback("act_start\n"),
		// Its snapshot; its release's id is the server's (pick), set there.
		forRestore("act_start --snapshot "+Quote(a.restore.Snapshot)+"\n"))
	// The watcher takes the answer's pipe of a release that syncs (watchSession).
	s += watchSession(byKind(a.kind, forRelease(a.sync != nil), forRollback(false), forRestore(false)))
	// Defined first: the fetch and not_live's callers use them.
	s += releaseImages(a.project, a.t)
	// get_images <dir> <against>, for the restart after a failed run:
	// under the shared image lock, a release's images restored in place
	// of against's (img restore), fetched again when an image it builds
	// is gone or was built with other build arguments; that build failing,
	// its bookmarks as they are (--as-built), never what a name holds. --restart: nothing refused, a data service the
	// rule would refuse held on the failed release's image its data ran,
	// in every one of the three (a fetch keeps the hold).
	s += `get_images() {
  image_lock shared fetching || return $?
  gi=0
  img restore --restart "$1" "$2" || { [ $? -eq ` + strconv.Itoa(ImagesRebuildExit) + ` ] && fetch_images "$1" && img restore --restart --fetched "$1" "$2"; } || img restore --restart --as-built "$1" "$2" || gi=$?
  image_unlock
  return "$gi"
}
`
	// The release lock is held until a dropped session's fetch ends, so
	// none is still running.
	// Its last line: what runs on the data now goes into its history
	// before anything reads it. A release killed past its switch ran its
	// run step's up on the image it holds the data on, and its img ran
	// never came (OrbStack cuts, round 8: a rollback then held the data
	// on the older image); a settle below that makes a service again
	// records it itself (ranOnData).
	s += `prev=$(readlink "$base/current" 2>/dev/null || true)
prev=${prev%/` + CodeDir + `}; rb_from=$prev
` + recoverFetch + `[ -z "$prev" ] || img ran "$base" "$base/$prev" cut || true
`
	// A rollback cut off past its switch (ActivatingFile: this script
	// holds the lock, so none runs), current its target: cut_from is the
	// release it left. A rollback finishes it (below); a release or a
	// restore leaves it as it is, marking that release rolled back as
	// the rollback would have.
	var noneLeft []string
	for _, word := range kindWords(
		// Never: a release marks no release rolled back.
		forRelease(false),
		// Cut past its switch, it has yet to mark the release it left, which it does at its
		// end (complete).
		forRollback(true),
		// Never: a restore marks no release rolled back, and a rollback after it goes back to
		// the one it left.
		forRestore(false)) {
		noneLeft = append(noneLeft, `[ "$ra_kind" != `+word+` ]`)
	}
	s += `read_activating || true
cut_from=$ra_from
if ` + strings.Join(noneLeft, " && ") + ` || [ "releases/$ra_id" != "$prev" ] || [ ! -d "$base/releases/${cut_from:-.}" ]; then cut_from=; fi
`
	leftMarked := `if [ -n "$cut_from" ] && [ ! -e "$base/releases/$cut_from/` + RolledBackFile + `" ]; then
  : >"$base/releases/$cut_from/` + RolledBackFile + `"
  devopsy --say info "$cut_from is marked rolled back: the rollback from it was cut off past its switch"
fi
`
	s += byKind(a.kind,
		// It replaces the cut rollback's target: the release that rollback left is marked as
		// the rollback would have.
		forRelease(leftMarked),
		// Never here: it finishes the cut rollback itself, and marks that release at its end
		// (pick, complete).
		forRollback(""),
		// As a release: its own release replaces the cut rollback's target.
		forRestore(leftMarked))
	return s
}

// syncParent is act_start's parent field of a release that syncs (the sync is the release's),
// nothing for one that does not.
func (a *activation) syncParent() string {
	if a.sync == nil {
		return ""
	}
	return " --parent " + Quote(a.sync.From)
}

// pick says which release this activation makes live, with not_live for all
// that follows: for a restore also its locks, and the release it makes.
func (a *activation) pick() string {
	return byKind(a.kind, forRelease(a.pickRelease()), forRollback(a.pickRollback()), forRestore(a.pickRestore()))
}

// pickRelease is a release's pick: the release the operator uploaded, by its id.
func (a *activation) pickRelease() string {
	return "id=" + Quote(a.id) + "\n" + NotLive
}

// pickRollback is a rollback's pick: the newest live release older than current, or the
// target of a rollback cut off past its switch, which it finishes.
func (a *activation) pickRollback() string {
	// Refused on a marked environment here, before its target is picked: nothing of the
	// rollback started, so a plain exit.
	s := partialGuard(a.t, a.project, "exit 1")
	// The newest live release older than current (images.RollbackTarget):
	// never a failed, rolled-back or still fetching one.
	// A cut rollback (cut_from) is finished, never followed by one
	// further back: current is its target, the release it left
	// (rb_from) the one to mark rolled back. $prev stays current until
	// the switch (the undo, not_live's words), then becomes rb_from:
	// what a failure goes back to.
	return s + `id=
if [ -n "$cut_from" ]; then
  id=${prev#releases/}; rb_from=releases/$cut_from
  devopsy --say info "finishing the rollback to $id from $cut_from, cut off past its switch"
fi
if [ -z "$id" ]; then
  # Its data services checked leniently first (exit 1, said): a refused
  # rollback runs no before or prepare step.
  id=$(img_checked rollback-target "$base") || { ` + actChecked("$?") + `; }
  devopsy --say info "rolling back to $id"
fi
act_set release "$id"
` + RollbackNotLive
}

// pickRestore is a full restore's pick: its snapshot, the locks it holds to its end, and the
// release it makes from the snapshot's copy.
func (a *activation) pickRestore() string {
	// A restore goes through a mark (a complete one clears it), as a
	// release that syncs does, but for a reset's cut in its wipe, which
	// only a reset completes: a restore leaves the data of a service
	// the snapshot holds nothing of as the wipe left it. Its release: made from the snapshot's
	// copy, pending until the switch, failed if it never goes live.
	return `snap="$snaps"/` + Quote(a.restore.Snapshot) + `
[ -f "$snap/` + SnapshotManifest + `" ] || { act_result refused; devopsy --say error "$base has no snapshot ` + inDQ(a.restore.Snapshot) + `"; exit 1; }
[ -L "$base/current" ] || { act_result refused; devopsy --say error "$base has no current release: release it first, then restore"; exit 1; }
` + settleSync(a.project) + syncLock("", "") + snapshotLock(false) + wipingRefusal(a.t, "nothing changed", activity.ResultRefused, "exit 1") + `[ -f "$snap/` + SnapshotManifest + `" ] || { act_result refused; devopsy --say error "$base has no snapshot ` + inDQ(a.restore.Snapshot) + `"; exit 1; }
export ` + RestoreByEnv + `=` + Quote(a.restore.By) + map[bool]string{true: " " + RestoreEnvEnv + "=1"}[a.restore.WithEnv] + `
id=$(devopsy ` + ReleaseIDFlag + ` "$base/releases")
act_set release "$id"
act_ph=prepare
devopsy --say info "restoring snapshot ` + inDQ(a.restore.Snapshot) + ` as release $id"
` + restoreSays(a.project, a.restore.WithEnv, false) + timerStart("restore_t") + NotLive + `mr=0
# A check: what it refuses (a format unknown, a config with no place for this target) it
# refuses before it makes anything.
(cd "$base/current" && ` + checkCall(a.project, []string{SnapshotStepFlag, "make-release"}) + ` "$snap" "$base/releases/$id") || mr=$?
[ "$mr" = 0 ] || { rm -rf "$base/releases/$id"; ` + actChecked(`"$mr"`) + `; }
`
}

// guards say where the release is, end the activation when it is gone, and
// hold its pending file until the switch.
func (a *activation) guards() string {
	s := `rel="$base/releases/$id"
code="$rel/` + CodeDir + `"
[ -d "$code" ] || { act_result refused; devopsy --say error "release $id is gone: removed while it waited for the release lock"; exit 1; }
`
	// A marked environment's refusal, the release there and failed (not_live).
	s += byKind(a.kind,
		forRelease(a.releaseMarkGuard()),
		// Never here: refused in its pick, before it picks its target.
		forRollback(""),
		// Never here: a restore runs on a mark, which a complete one clears, and a reset's
		// cut in its wipe is refused in its pick, under its locks.
		forRestore(""))
	if a.pending() {
		// Held until the switch: --releases tells this release in
		// progress from one cut off before (ReleasesScript), whatever
		// else holds the release lock.
		s += `if [ -e "$rel/` + PendingFile + `" ]; then
  exec 7<"$rel/` + PendingFile + `"
  flock -w 5 7 || true
fi
`
	}
	return s
}

// releaseMarkGuard is a release's refusal on a marked environment: one that does not sync
// refuses every mark (partialGuard), and one that syncs, whose copy completes a mark, only a
// reset cut in its wipe (wipingGuard).
func (a *activation) releaseMarkGuard() string {
	if a.sync == nil {
		return partialGuard(a.t, a.project, "not_live 1 "+NotLiveSaid)
	}
	return a.sync.wipingGuard(a.t, activity.ResultRefused, "not_live 1 "+NotLiveSaid)
}

// pending says the activation's release is pending until its switch (PendingFile, held on fd
// 7 from guards to goLive).
func (a *activation) pending() bool {
	return byKind(a.kind,
		// Since its upload.
		forRelease(true),
		// Never: its release went live before, and is live.
		forRollback(false),
		// Since its release was made from the snapshot's copy (make-release).
		forRestore(true))
}

// beforeSteps run in the current release, before anything changes.
func (a *activation) beforeSteps() string {
	// Its own steps, read from its release's config on the server (steps), checked first: a
	// restored release that gives it none refuses, said once. They run in the current
	// release, as a release's do, the restored release's code exported for them.
	own := `rb_code="$rel/` + CodeDir + `"; export rb_code
(cd "$base/current" && ` + a.steps("check") + ` "$rb_code") || not_live $? ` + NotLiveChecked + `
` + inDir(`"$base/current"`, a.steps("before")+` "$rb_code"`, "not_live $? "+Quote("its remote before step")) + `unset rb_code
`
	return "act_ph=before\n" + byKind(a.kind,
		// The checkout's before:.
		forRelease(a.checkoutBefore()),
		// Its own: the restored release's rollback:.
		forRollback(own),
		// Its own steps (stepsWord), the restored release's.
		forRestore(own))
}

// checkoutBefore are a release's remote before steps, the checkout's, run in the current
// release: skipped, and said, when nothing is current.
func (a *activation) checkoutBefore() string {
	if len(a.p.Before) == 0 {
		return ""
	}
	s := "if [ -n \"$prev\" ]; then\n"
	for _, args := range a.p.Before {
		s += a.step("before", `"$base/current"`, args, "not_live $? "+Quote("its remote before step 'devopsy "+strings.Join(args, " ")+"'"))
	}
	return s + "else\n  devopsy --say warning \"no current release: remote before steps skipped\"\nfi\n"
}

// links give the release its shared files.
func (a *activation) links() string {
	s := ""
	// Every link is relative, from releases/<id>/code/.devopsy up to $base
	// (toBase), so the release root moves with a plain mv.
	s += `# Always linked, so editing the server's .env applies without a new release.
touch "$base/shared/.env"
for f in "$base"/shared/* "$base"/shared/.[!.]*; do
  [ -e "$f" ] || [ -L "$f" ] || continue
  # devopsy's own temporaries, a cut edit's: never the project's.
  case "${f##*/}" in ` + strings.Join(sharedTemporaries, "|") + `) continue ;; esac
  rm -rf "$code/.devopsy/${f##*/}"
  ln -s "` + toBase + `shared/${f##*/}" "$code/.devopsy/${f##*/}"
done
`
	// inherit.env (a child's, from its parent's inherit:) likewise: --inherit
	// and a sync write it into a running release.
	s += `ln -sfn "` + toBase + `shared/` + InheritFile + `" "$code/.devopsy/` + InheritFile + `"
`
	// The project's and the instance's .env, shared by their environments:
	// linked even when missing, so one created later applies too. Each
	// level is a directory above $base.
	for _, l := range a.t.Levels {
		up := toBase + strings.Repeat("../", strings.Count(a.t.Path, "/")-strings.Count(l.Dir, "/"))
		s += fmt.Sprintf("ln -sfn %s.env \"$code/.devopsy/%s\"\n", up, l.Link)
	}
	// The snapshot's variables linked in place of the server's.
	s += byKind(a.kind,
		// Never: it brings no variables.
		forRelease(""),
		// Never: it brings no variables.
		forRollback(""),
		// With --with-env.
		forRestore(a.snapshotEnvLinks()))
	return s
}

// snapshotEnvLinks are a restore's links with --with-env, nothing without: the new release
// reads the snapshot's variables (a file it carries) from its checks to its data step, which
// puts them into shared/: its images are listed and fetched for them, compose's own .env read
// included.
func (a *activation) snapshotEnvLinks() string {
	if !a.restore.WithEnv {
		return ""
	}
	return `[ ! -f "$snap/` + SnapshotData + `/shared.env" ] || ln -sfn "$snap/` + SnapshotData + `/shared.env" "$code/.devopsy/.env"
[ ! -f "$snap/` + SnapshotData + `/inherit.env" ] || ln -sfn "$snap/` + SnapshotData + `/inherit.env" "$code/.devopsy/` + InheritFile + `"
`
}

// checks are prepare and what refuses an activation before its images: after a syncing
// release's exports, seven rows in the order they run, each answered for every kind. A new
// check is a row copied, so it is never written for two kinds with the third left out.
func (a *activation) checks() string {
	s := "act_ph=prepare\n"
	// A release that syncs: its sync's exports, read by the checks below.
	s += byKind(a.kind, forRelease(a.syncChecksExports()), forRollback(""), forRestore(""))

	checked := func(call string) string {
		return "(cd \"$code\" && " + call + ") || not_live $? " + NotLiveChecked + "\n"
	}

	// 1. Its role and its imports (--prepare-release, internals/roles.md).
	prepare := fmt.Sprintf(PrepareScript, checkCall(a.project, []string{"--prepare-release"}))
	s += byKind(a.kind,
		forRelease(prepare),
		// Never: the check would fail a rollback exactly when one is needed, the proxy down,
		// and its release keeps the imports it was released with.
		forRollback(""),
		// Its release is new, made from a snapshot of another moment or server, with no
		// imports of its own.
		forRestore(prepare))

	// 2. Its prepare steps, in the release it makes current.
	ownPrepare := inDir(`"$code"`, a.steps("prepare"), "not_live $? "+Quote("its prepare step"))
	s += byKind(a.kind,
		// The checkout's prepare:.
		forRelease(a.checkoutPrepare()),
		// Its own, read from its config on the server: its rollback:.
		forRollback(ownPrepare),
		// Its own steps (stepsWord).
		forRestore(ownPrepare))

	// 3. The variables compose requires (--missing-vars), never found missing once live. Once
	// it passes, the check also warns of each value the release's file has from the config
	// that the server's files hide (cli.sayHiddenConfig), against those files as this
	// activation reads them: each kind answers with the check, so each says it, and a kind
	// that had to stay silent would answer so here, the check never told the kind.
	missing := checked(checkCall(a.project, []string{"--missing-vars"}))
	s += byKind(a.kind,
		// The config's lines as this release just wrote them.
		forRelease(missing),
		// The config's lines as its older release wrote them.
		forRollback(missing),
		// The config's lines its release was made with (the snapshot's own, or for another
		// target's snapshot those of its config for this one: make-release), against the
		// variables the restore brings.
		forRestore(missing))

	// 4. Its names (--check-names): another environment's compose project of the same name, or
	// a network the project names that another project owns already, which they would share
	// (cli.ProjectConflict, cli.NetworkConflicts). It reads compose's configuration, which
	// fails while a required variable is unset: after the prepare steps that make them (a
	// first release's secrets) and --missing-vars, or it would pass unchecked.
	names := checked(checkCall(a.project, []string{"--check-names"}) + ` "$base"`)
	s += byKind(a.kind,
		forRelease(names),
		// Never: its code was checked at its own release here.
		forRollback(""),
		// Its code, an older snapshot's or another server's, was never checked against what
		// owns the networks here now.
		forRestore(names))

	// 5. Its mounts (--check-mounts, internals/data.md), reading compose's configuration as
	// the names do.
	s += byKind(a.kind,
		// Mounts whose data would not be what the labels say: a writable one in the release's
		// tree, data or an owner with no entry, an entry with two owners, ./mnt whole
		// writable, an owned path through a link (cli.CheckMounts); and the util image the
		// owners' step needs after the switch.
		forRelease(checked(checkCall(a.project, []string{"--check-mounts"}))),
		// What the restored release's owners' step needs after the switch, and only that (its
		// labels refuse nothing): the util image, which may have been pruned since, and no
		// owned entry a link.
		forRollback(checked(checkCall(a.project, []string{"--check-mounts", "restored"}))),
		// The same, its labels read as leniently: they passed at their own release, and
		// --no-code is the way around one this devopsy no longer reads. It names its
		// snapshot: the entries it carries are replaced, their links checked in its tars (6).
		forRestore(checked(checkCall(a.project, []string{"--check-mounts", "restored"})+` "$snap"`)))

	// 6. Its snapshot's tars (check-tars), read and checked whole before anything stops
	// (devopsy's own, still checked: they sit on disk), in the restored code, whose binds the
	// restored data meets.
	s += byKind(a.kind,
		// Never: it brings no data.
		forRelease(""),
		// Never: it brings no data.
		forRollback(""),
		forRestore(checked(checkCall(a.project, []string{SnapshotStepFlag, "check-tars"})+` "$snap"`)))

	// 7. What its up would start, judged by the server's door (checkStart), last: a refused
	// activation builds and pulls nothing.
	s += byKind(a.kind, forRelease(a.checkStart()), forRollback(a.checkStart()), forRestore(a.checkStart()))
	return s
}

// syncChecksExports are what a release that syncs exports before its checks, nothing for one
// that does not.
func (a *activation) syncChecksExports() string {
	if a.sync == nil {
		return ""
	}
	s := ""
	if a.sync.Images != "" {
		// The parent's data's windows, for the check before the fetch (img
		// check) and the take-over once the copy is complete.
		s += a.sync.imagesExport()
	}
	// What the sync inherits this time, in the pending files (the
	// operator's, or the child's own from a parent on its server):
	// the checks before the switch (prepare, --missing-vars, the
	// images) see what the release will run with, as a first
	// release's do in inherit.env. Read only where they exist.
	return s + a.sync.sameServerExport() + "export " + InheritPendingEnv + "=\"$base\"/" + Quote(SyncInheritPending(a.sync.ID)) + "\n"
}

// checkoutPrepare are a release's prepare steps, the checkout's, run in the new release.
func (a *activation) checkoutPrepare() string {
	s := ""
	for _, args := range a.p.Prepare {
		s += a.step("prepare", `"$code"`, args, "not_live $? "+Quote("its prepare step 'devopsy "+strings.Join(args, " ")+"'"))
	}
	return s
}

// checkStart is the server's judge of what the release's up would start (--check-start: the
// door's vets, nothing without a door), before its images: a refused release builds and pulls
// nothing, and nothing live changes, the watcher still armed.
func (a *activation) checkStart() string {
	return "(cd \"$code\" && " + checkStartCall(a.project, false) + ") || not_live $? " + NotLiveChecked + "\n"
}

// checkStartImages is the server's judge of the images' own labels (--check-start images) in the
// fetch's chain, run in the release ($1), its failure read by fr_checked.
func checkStartImages(project string) string {
	return `{ (cd "$1/` + CodeDir + `" && ` + checkStartCall(project, true) + `) || { fr_rc=$?; fr_checked; }; }`
}

// imgRefusing is the fetch's chain running img_checked with args, its failure read by
// fr_checked, its exit kept in fr_rc.
func imgRefusing(args string) string {
	return `{ img_checked ` + args + ` || { fr_rc=$?; fr_checked; }; }`
}

// fetch makes the server log, then gets the release's images, the last
// stretch that a session gone cancels.
func (a *activation) fetch() string {
	s := "act_ph=images\n"
	// The server log, written past the switch whatever happens to the session (followOutput),
	// made before anything is fetched or stops (a release snapshot's stopped pass, the data
	// step): a full disk or a bad mode fails here, the release not live, with nothing to undo.
	s += logMadeOr(`"$rel"`, ServerLogFile, notLiveLog)
	// The failed mark's spare, made with the log for a release no upload made (a restore's): a
	// disk that cannot make it made no log either.
	s += `( : >>"$rel/` + FailedSpareFile + `" ) 2>/dev/null || true
`
	// fetch_release: the release's images under the shared lock,
	// undone before the lock goes on a failure or a signal, so no
	// removal comes in between: a new release's own images are
	// bookmarked, so they go with it, and its fetch tags go (img undo; a
	// rollback's target keeps its bookmarks). A
	// signal only sets fetch_sig: the fetch's child gets it too and
	// fails, and the same path undoes it, with signals and SIGPIPE
	// ignored from there on, so neither a second Ctrl-C nor a write to
	// a gone session stops it. A session that drops without a signal
	// (CI's -T) leaves FetchingFile, which the next activation, --destroy
	// and --releases remove recover; a rollback writes none, which
	// would mark a good release failed.
	// A new release: its data services against their data's history
	// first (img check, refused: a refused release builds and pulls
	// nothing), then its fetch and its record (img record: the listing,
	// the bookmarks, devopsy's compose file). A rollback: its images
	// restored against the release it leaves (img restore, which checks
	// its data services before any pull), fetched again only when an image
	// it builds is gone (ImagesRebuildExit); a full restore checks nothing (--restore:
	// its data and their history come back from the snapshot). A signal
	// during either (img ignores it) skips the fetch.
	// A check's failure sets the activity's result and the chain's exit through act_checked
	// (fr_checked), a rollback's restore too once its exit is not the rebuild's, tested first:
	// a rebuild goes on, its result not yet decided.
	restored := func(flag string) string {
		return `{ img_checked restore ` + flag + `"$1" "$base/$rb_from" || { fr_rc=$?; if [ "$fr_rc" -eq ` + strconv.Itoa(ImagesRebuildExit) + ` ]; then [ -z "$fetch_sig" ] && fetch_images "$1" && ` + imgRefusing(`restore `+flag+`--fetched "$1" "$base/$rb_from"`) + `; else fr_checked; fi; }; }`
	}
	fetchStep := byKind(a.kind,
		// Checked against its data's history, fetched, recorded; a sync says what the operator
		// ran, for the refusal's words (--again).
		forRelease(`{ [ -z "$fetch_sig" ] && `+imgRefusing(`check `+a.sync.againArg()+`"$1"`)+` && [ -z "$fetch_sig" ] && fetch_images "$1" && img record "$1" ${prev:+"$base/$prev"}; }`),
		// Restored from its bookmarks against the release it leaves, its data services
		// checked first.
		forRollback(restored("")),
		// Restored from its snapshot's bookmarks, nothing checked: its data and their history
		// come back together.
		forRestore(restored("--restore ")))
	// The images' own labels, judged by the server's door once they are here (--check-start
	// images: a LABEL of an image the first judge never read), in the fetch's chain whole, so a
	// refusal is the fetch's failure: undone under the image lock still held, a release
	// snapshot's stopped pass skipped.
	fetchStep += ` && [ -z "$fetch_sig" ] && ` + checkStartImages(a.project)
	// A release with snapshots on, replacing a current one, takes the
	// snapshot of what it replaces (part 4 of snapshots): its locks and
	// check before the fetch, its first pass during it, its stopped pass
	// inside the stretch that cancels, leaving the services stopped for
	// the run step to start under the new code, and its tars from the
	// mirror after, detached (release-tar).
	// A restore takes one too, of the data it replaces (its first write
	// turns the snapshot's lines into its own: restore-data).
	// The sync and snapshot locks the snapshot is taken under.
	locksHeld := byKind(a.kind,
		// Taken for it, and given up once its stopped pass ran.
		forRelease(false),
		// Never asked: it takes no release snapshot.
		forRollback(false),
		// Held already, from its pick to its end.
		forRestore(true))
	if a.releaseSnap() {
		s += releaseSnapshotSetup(a.t, a.project, locksHeld)
	}
	s += `fetch_release() {
  image_lock shared fetching || return $?
  fr=0
` + map[bool]string{true: releaseSnapshotFirstPass(a.project), false: ""}[a.releaseSnap()] + `  ` + fetchStep + ` || fr=$?
` + map[bool]string{true: releaseSnapshotStopped(a.project, locksHeld), false: ""}[a.releaseSnap()] + `
  # Disarmed here, under the lock, by taking the watcher's file away,
  # atomically against the watcher, which takes it before it signals:
  # when it got there first, its SIGTERM is on its way, or here, and the
  # fetch is undone like one interrupted. With a heartbeat, only on the
  # session's next byte (waitBeat): a session that went silent shortly
  # before never sees its release go live. Past this, the release goes
  # on.
  if [ -n "${watch_pid:-}" ]; then
` + waitBeat("fetch_sig=1") + `  fi
  # The watcher fired: nobody reads the session, whose buffers may be
  # full, and a write there would block the undo with the lock held.
  ws_gone=
  [ -z "${watch_pid:-}" ] || [ ! -e "$ws_armed.fired" ] || ws_gone=1
  [ -z "${watch_pid:-}" ] || rm -f "$ws_armed.off" "$ws_armed.fired"
  [ -z "$fetch_sig" ] || fr=130
  # Past this point the release goes on, and signals are ignored to its
  # end: a trapped one still kills the foreground child (rm, ln, mv in
  # make_current), which set -e turns into the script's end, halfway
  # through the switch, and one stopping the run step left its
  # grandchildren running into the restart. Ignored, children inherit
  # that.
  if [ "$fr" -eq 0 ]; then
    trap '' INT TERM HUP
  fi
  if [ "$fr" -ne 0 ]; then
    trap '' INT TERM HUP PIPE
    set +e
    if [ -n "$ws_gone" ]; then
      ` + proofsKept(`"$1"`) + `      exec >>"$1/` + ServerLogFile + `" 2>&1
      ` + sectionLine(`"$1/`+ServerLogFile+`"`, "cancel.$$") + `
      devopsy --say warning "the session is gone: undoing the fetch"
    fi
    [ -z "$fetch_sig" ] || devopsy --say error "the images' fetch was interrupted"
    ` + a.undo(`"$1"`) + `
  fi
  image_unlock
  return "$fr"
}
fetch_sig= fi_failed=
# A check's failure in the fetch's chain, its exit in fr_rc: the activity's result and the
# chain's exit act_checked's (a refusal refused, a wait that ran out busy, its 75 kept), nothing
# live having changed.
fr_checked() {
  act_checked "$fr_rc"
  return "$act_cx"
}
trap 'fetch_sig=1' INT TERM HUP
trap '' PIPE
`
	fetching := `: >"$rel/` + FetchingFile + `"
`
	s += byKind(a.kind,
		// Marked until its images are ready: killed outright meanwhile, the next holder of
		// the lock marks it failed and bookmarks what it got (img recover).
		forRelease(fetching),
		// Never: it would mark a good release failed.
		forRollback(""),
		// None: img recover settles a marked fetch as a release's, bookmarking what its names
		// hold over its listing, and a restore's listing is its snapshot's own. Killed
		// outright in its fetch, its release is left pending, INCOMPLETE in --releases, as a
		// release cut between its upload and its activation is: a cut before the switch,
		// with nothing live changed.
		forRestore(""))
	s += `fr=0
fetch_release "$rel" || fr=$?
[ "$fr" -eq 0 ] || [ -z "$fetch_sig" ] || fr=130
# A write before the marker goes: a session gone during the fetch that
# watchSession did not see (none on -t, which gets HUP) fails here (PIPE
# is ignored, so the write fails and set -e ends it), the marker kept for
# img recover and current as it was, through not_live (whose hook starts
# what a release snapshot's stopped pass left stopped). img record ignores
# SIGPIPE, so nothing died sooner.
[ "$fr" -ne 0 ] || devopsy --say info "the images of $id are ready" || { act_result cancelled; not_live 1; }
rm -f "$rel/` + FetchingFile + `"
# Each failure of the fetch's chain said its own error (img check, the
# images' judge, a lock given up, an interrupt) but compose's (fi_failed).
if [ "$fr" -ne 0 ]; then
  # An interrupt ends it cancelled, over what a check it cut gave (fr_checked), but a refusal.
  [ -z "$fetch_sig" ] || [ "${act_r:-}" = ` + activity.ResultRefused + ` ] || act_result ` + activity.ResultCancelled + `
  [ -z "${fi_failed:-}" ] || [ -n "$fetch_sig" ] || not_live "$fr" "its images' fetch"
  not_live "$fr" ` + NotLiveSaid + `
fi
`
	return s
}

// restoreData is the data step, between the images and the switch.
func (a *activation) restoreData() string {
	return byKind(a.kind,
		// None: it brings no data, and a sync's copy comes once it is current (runStretch).
		forRelease(""),
		// None: it brings no data.
		forRollback(""),
		forRestore(a.snapshotData()))
}

// snapshotData is a restore's data step: its snapshot's data written under the current
// release, before the switch.
func (a *activation) snapshotData() string {
	// The data, once the images are ready and past the point a session
	// gone cancels: before its first write a failure starts the set
	// again; from it the set stays down under a restore mark. Nothing
	// interrupts it, so its output goes to the server's log from here
	// (followOutput's marker tells the operator's devopsy it goes on),
	// and a failure undoes the fetch itself (img undo, under the image
	// lock taken again: undoLocked).
	return "act_ph=data\n" + followOutput(`"$rel"`, ServerLogFile) + `ln -sfn "` + toBase + `shared/.env" "$code/.devopsy/.env"
ln -sfn "` + toBase + `shared/` + InheritFile + `" "$code/.devopsy/` + InheritFile + `"
[ -z "${rs_id:-}" ] || export ` + RestoreSnapshotEnv + `="$rs_id"
rd_status=0
` + a.snapStep("restore-data", `"$snap"`, `"$rel"`) + ` || rd_status=$?
if [ "$rd_status" != 0 ]; then
  set +e
  # The fetch settled first (img undo): what the settle below starts again,
  # or makes again (images.Recreate), runs the current release's images by
  # its bookmarks, which the restore's fetch never moved.
` + a.undoLocked() + `` + killedSays(a.t, a.project, "rd_status", "nothing restored") + `  # Past its first write the mark says what is left, which devopsy says from where it runs (restoreOutcome).
  rd_said=` + NotLiveSaid + `
  ! read_mark || [ "$mk_kind" != ` + IncompleteRestore + ` ] || rd_said=` + NotLiveTold + `
  not_live 1 "$rd_said"
fi
` + sayTook("restore_t", `"snapshot `+inDQ(a.restore.Snapshot)+`'s data restored"`)
}

// goLive is the switch.
func (a *activation) goLive() string {
	s := ""
	// From the switch on, $prev is what a failure goes back to.
	s += byKind(a.kind,
		// The release it replaces, as it is.
		forRelease(""),
		// The release it leaves, which for a cut rollback it finishes is not current (pick).
		forRollback("prev=$rb_from\n"),
		// The release it replaces, as it is.
		forRestore(""))
	// The mark's last field: a restore's snapshot.
	snapField := byKind(a.kind, forRelease(""), forRollback(""), forRestore(a.restore.Snapshot))
	// The mark before the pending file goes: a shell killed between them
	// leaves a release still INCOMPLETE, whose mark --status and
	// --releases ignore (its id is not current).
	// From the mark on, an end nothing set is left to the sweep's cut (actByState), which
	// --status says too.
	s += `act_ph=switch
printf '%s\t%s\t%s\t%s\n' "$id" ` + a.kind.word() + ` "${prev#releases/}" ` + Quote(snapField) + ` >"$base/` + ActivatingFile + `" || not_live 1 "the activating mark's write"
act_ph=live
`
	if a.pending() {
		s += `rm -f "$rel/` + PendingFile + `"
exec 7<&-
`
	}
	s += `make_current "releases/$id"
act_note ` + activity.KindSwitch + ` --release "$id"
[ -z "${pr_role:-}" ] || act_note ` + activity.KindRole + ` --role "$pr_role"
`
	if a.releaseSnap() {
		s += `[ -z "${rs_id:-}" ] || ` + a.snapStep("release-record", Quote("live"), `"$rel"`) + ` || true
` + `[ -z "${rs_id:-}" ] || export ` + HeldStopsEnv + `=1
`
	}
	s += `devopsy --say info "current is now $id" || true
`
	return s
}

// what names the activation in its outcome.
func (a *activation) what() string {
	return byKind(a.kind,
		forRelease("release $id"),
		forRollback("the rollback to $id"),
		// Its release's id is the server's, said with what made it.
		forRestore("the restore as release $id"))
}

// restartPrevious brings the release before back after a failure, in the
// failure's branch, failed_end defined: each way it ends says the outcome through it.
func (a *activation) restartPrevious() string {
	// The previous release, back after a failed run, restarts with its own
	// images and its own run step: its config's rollback:, else its
	// release: (ReleaseStepsFlag).
	// The previous release runs its own images by its bookmarks, which the
	// new release's fetch never moved; a floating tag the new one pulled
	// stays the registry's.
	// Not on a partial copy (a sync's that went wrong): the previous
	// release's code would run on it.
	says := func(kind string) string {
		return "not restarting ${prev#releases/}: " + MarkSays(kind, "$mk_from", "", "the data", "", IncompleteWhy)
	}
	s := `    if read_mark; then
      act_result ` + activity.ResultRolledBackDown + ` "$act_fs"
      if [ "$mk_kind" = ` + IncompleteImport + ` ]; then
        devopsy --say warning "` + says(IncompleteImport) + `" ` + importFixes(a.t, "mk_from") + `
      elif [ "$mk_kind" = ` + IncompleteRestore + ` ]; then
        devopsy --say warning "` + says(IncompleteRestore) + `" ` + restoreFixes(a.t, "mk_from") + `
      else
        devopsy --say warning "` + says(IncompleteCopy) + `" ` + syncFixes(a.t) + `
      fi
      failed_end "${prev#releases/} is current again, not restarted"
      rm -f "$base/` + ActivatingFile + `"; exit "$status"
    fi
    get_images "$base/$prev" "$rel" || {
      gi_s=$?
      devopsy --say warning "getting the images of ${prev#releases/} failed ($gi_s): restarting it anyway"
      # Its data services still held where the failed release's image ran
      # on their data, without the image lock or Docker (img hold):
      # never its old compose file's older image on that data.
      img hold "$base/$prev" "$rel" || true
    }
`
	// What it would start, judged by the server's door as its run step's
	// up will be (--check-start, the file's vets, then its images' own
	// labels, as get_images left them), before anything of it changes:
	// its run step may stop services or raise a hold page before its up.
	s += a.restartGate([]string{checkStartCall(a.project, false), checkStartCall(a.project, true)},
		"this server's check refuses it too, for what it says above", "what the failed release left running still runs, as its run step left it, until a release goes live")
	// Its entries of mnt to their owners, by its own labels: the new
	// release's may have given them to others. A warning: it goes on, and
	// the outcome is failed_end's error.
	s += `    (cd "$base/current" && ` + devopsyCall(a.project, []string{"--mnt-owners", "restored"}, false) + `) || devopsy --say warning "giving the entries of mnt and the named volumes to their owners failed ($?): restarting ${prev#releases/} anyway"
`
	// No bind source of it may lead out of its entry through a link in
	// the data as the failed release left it (a sync's copy, a restore's):
	// as a rollback checks before its switch (review).
	s += a.restartGate([]string{devopsyCall(a.project, []string{"--check-mounts", "restored", "restart"}, false)},
		"what the failed release started still runs, from its code, until a release goes live", "")
	s += `    devopsy --say info "restarting ${prev#releases/} with its own run step"
    restart_failed=
    ` + inDir(`"$base/current"`, devopsyCall(a.project, []string{"--release-steps", "restart", "run"}, false), `{ devopsy --say warning "restarting ${prev#releases/} failed too ($?): its services may be down" `+sayRemedies(SeeHint(HintAddress(a.t), "what runs", "--status"))+`; restart_failed=1; }`) + `    img ran "$base" "$base/$prev" || true
`
	// What the restart did not start again of what devopsy stopped leaves the release before
	// down: the record's step for it, as after a run step that went through (runStretch), the
	// sync's for all it names, else a release snapshot's. Any failure leaves the release before
	// down as one left down does; one that went through takes back what the sync's finish left
	// down.
	restartStart := func(call string) string {
		return call + ` && act_down= || { act_left_down $? || true; restart_failed=1; }
`
	}
	var starts []string
	if a.sync != nil {
		starts = append(starts, `[ -n "${sync_left:-}" ]; then
      `+restartStart(`(cd "$base/current" && `+devopsyCall(a.project, []string{"--sync-services", "start-left"}, false)+`)`))
	}
	if a.releaseSnap() {
		starts = append(starts, `[ -n "${rs_id:-}" ]; then
      `+restartStart(a.snapStep("release-record", Quote("done"), `"$rel"`)))
	}
	if len(starts) > 0 {
		s += "    if " + strings.Join(starts, "    elif ") + "    fi\n"
	}
	return s
}

// restartGate is a check of the restart after a failed release, checks run in current one after
// the other until one fails, that refuses the restart in one shape: "not restarting <id>:
// <why>", its detail when there is one, and the fix to release again once what the check says
// is fixed, or, for a failed check's exit of the moment (againCodes), to try the release again;
// then the activation's mark goes and the failure's exit stands.
func (a *activation) restartGate(checks []string, why, detail string) string {
	release := "devopsy @" + HintAddress(a.t) + " --release"
	say := func(fix string) string {
		// A warning: the outcome is failed_end's error, said last.
		line := `devopsy --say warning "not restarting ${prev#releases/}: ` + why + `"`
		if detail != "" {
			line += ` "` + detail + `"`
		}
		return line + " " + sayRemedies(report.Fix(fix, release))
	}
	return `    rg=0
    (cd "$base/current" && ` + strings.Join(checks, " && ") + `) || rg=$?
    if [ "$rg" -ne 0 ]; then
      act_result ` + activity.ResultRolledBackDown + ` "$act_fs"
      case $rg in
        ` + againCodes + `) ` + say("try again:") + ` ;;
        *) ` + say("once what the check says is fixed:") + ` ;;
      esac
      failed_end "${prev#releases/} is current again, not restarted"
      rm -f "$base/` + ActivatingFile + `"; exit "$status"
    fi
`
}

// againCodes is the case pattern of a check's exits of the moment, which the same release may
// pass later (restartGate): --check-start's refusal of the moment (CheckStartAgain) and any
// check's wait that ran out (LockGaveUpExit).
var againCodes = strconv.Itoa(CheckStartAgain) + "|" + strconv.Itoa(LockGaveUpExit)

// runStretch is what runs on the new release: owners, a sync, the run step.
func (a *activation) runStretch() string {
	s := ""
	// The entries of mnt created when missing and given to their owners
	// (cli.MntOwnerLabel), right after the switch, from the labels of
	// what is now current: it changes live data, so never before it.
	// Before a sync, whose first one creates the services with data
	// before its finish hook, and before the run step. A failure is a
	// failed run step: the usual way back.
	ownersBy := func(args ...string) string {
		return `(cd "$base/current" && ` + devopsyCall(a.project, append([]string{"--mnt-owners"}, args...), false) + `) || { status=$?; failed="giving the entries of mnt and the named volumes to their owners"; act_fs=owners; }
`
	}
	owners := byKind(a.kind,
		// By its labels, which its mounts check passed: one that does not read fails it.
		forRelease(ownersBy()),
		// By the restored release's labels, where one this devopsy cannot read only warns
		// (restored): a rollback never fails for them, as it never checks roles or imports.
		forRollback(ownersBy("restored")),
		// As a rollback's: its labels passed at their own release, and --no-code is the way
		// around one this devopsy no longer reads.
		forRestore(ownersBy("restored")))
	// failed names what failed, in the failure's words ("<failed> failed (<status>)").
	failed := byKind(a.kind,
		// The checkout's run step, which its operator knows by its words.
		forRelease("'devopsy "+strings.Join(a.p.Run, " ")+"'"),
		// Its own, read on the server.
		forRollback("the run step"),
		// Its own, read on the server.
		forRestore("the run step"))
	// act_fs is the step a failure here names in the activity: the owners', the sync's, else
	// the run step's.
	s += "status=0\nfailed=" + Quote(failed) + "\nact_fs=run\n"
	// The server's log starts here, after the switch (signals ignored
	// from before it, and its one write tolerates a gone session) and
	// after a sync, which has its own way through a dropped session
	// (syncWait) and whose copy's lines reach the session's log from the
	// push, so --log shows them in their place. followOutput ignores PIPE
	// again, which a sync's end restores.
	follow := followOutput(`"$rel"`, ServerLogFile)
	s += byKind(a.kind,
		// The log, then the owners; when it syncs, the owners, the sync, then the log.
		forRelease(a.ownersSyncFollow(owners, follow)),
		forRollback(follow+owners),
		// The owners alone: its data step started the server's log (snapshotData).
		forRestore(owners))
	// The run step, once the owners and a sync went through.
	ownRun := `if [ "$status" = 0 ]; then
  ` + inDir(`"$base/current"`, a.steps("run"), stepFailed("status")) + `fi
`
	s += byKind(a.kind,
		// The checkout's run:, said and timed.
		forRelease(`if [ "$status" = 0 ]; then
`+runningLine(a.p.Run, "run")+`  `+timerStart("run_t")+`  `+inDir(`"$base/current"`, stepCall(a.project, a.p.Run), stepFailed("status"))+`  [ "$status" != 0 ] || `+sayTook("run_t", Quote("'devopsy "+strings.Join(a.p.Run, " ")+"' done"))+`fi
`),
		// Its own: its rollback:.
		forRollback(ownRun),
		// Its own steps (stepsWord).
		forRestore(ownRun))
	// What its sync's finish left down (sync_left), once the run step went through: the
	// record's one step for all it still names, a release snapshot's set included, one start
	// and one note.
	var starts []string
	if left := byKind(a.kind,
		forRelease(a.syncStartLeft()),
		// Neither syncs.
		forRollback(""),
		forRestore("")); left != "" {
		starts = append(starts, left)
	}
	if a.releaseSnap() {
		// Only once something started them: the run step, else the restart
		// of the release before (below). A cut sync's copy or a failed
		// restore keeps them down, its record saying so.
		starts = append(starts, `[ -n "${rs_id:-}" ]; then
  `+startedStep(a.t, a.what(), "release-record", a.snapStep("release-record", Quote("done"), `"$rel"`), ":"))
	}
	if len(starts) > 0 {
		s += `if [ "$status" != 0 ]; then
  :
elif ` + strings.Join(starts, "elif ") + "fi\n"
	}
	// What ran on the data, failed or not, before a restart replaces it:
	// the history the next activation's checks and holds go by.
	ran := `img ran "$base" "$rel" || true
`
	s += byKind(a.kind,
		forRelease(ran),
		forRollback(ran),
		// Not here: a restore records what ran only once restored started its set on
		// the images it holds (complete; startLeftDown makes again what another image
		// runs): a data service its run step left as it was is still the
		// container that ran the replaced data, on that data's image, which would become
		// the restored data's newest. A failed one ran
		// nothing on the restored data but its hold.
		forRestore(""))
	return s
}

// ownersSyncFollow is a release's stretch between its switch and its run step: the server's
// log (follow), then the owners; when it syncs, the owners, the sync, then the log.
func (a *activation) ownersSyncFollow(owners, follow string) string {
	if a.sync == nil {
		return follow + owners
	}
	return owners + `if [ "$status" = 0 ]; then
` + a.sync.exports(a.t) + `cd "$base/current"
` + syncBlock(a.project, "the release does not go live", true, "") + `cd "$base"
# A finish it did not accept leaves no file of its own: whatever one left goes.
rm -f "$base/` + LeftDownFile + `"
[ "$status" = 0 ] || { failed="the sync"; act_fs=sync; }
else
  [ -z "${` + InheritPendingEnv + `:-}" ] || rm -f "$` + InheritPendingEnv + `"
fi
` + follow
}

// syncStartLeft is a release's arm of the starts after its run step when it syncs (runStretch):
// what its sync's finish left down (sync_left), started by the record's one step.
func (a *activation) syncStartLeft() string {
	if a.sync == nil {
		return ""
	}
	return `[ -n "${sync_left:-}" ]; then
  ` + startedStep(a.t, a.what(), "start-left", `(cd "$base/current" && `+devopsyCall(a.project, []string{"--sync-services", "start-left"}, false)+`)`, ":")
}

// failure is the way back from a failed run stretch.
func (a *activation) failure() string {
	s := ""
	// A failure while Docker does not answer (the machine shutting down,
	// whose stop ended the run step, or the daemon gone): the restart and
	// the report could only fail too, current back on images nothing
	// restored. Left as an activation cut off past its switch instead,
	// its mark kept, which --status names and the next release finishes.
	// timeout: a daemon stopping can hang a call, under the lock.
	s += `if [ "$status" != 0 ] && ! { if command -v timeout >/dev/null 2>&1; then timeout 5 docker version; else docker version; fi; } >/dev/null 2>&1; then
  devopsy --say error "$failed failed ($status) and Docker does not answer: nothing restarted, the release is left as one cut off past its switch" ` + sayRemedies(report.Hint("once Docker answers again, to see how to finish it:", "devopsy @"+HintAddress(a.t)+" --status")) + `
  act_leave
  exit "$status"
fi
`
	// What the failed run step started, taken down before current goes back.
	restoreDown := byKind(a.kind,
		// Not here: the restart of the release before replaces it, and with nothing current
		// it goes down below.
		forRelease(""),
		// Not here: the restart of the release it left replaces it.
		forRollback(""),
		// A restore whose run step failed keeps its mark, so the previous
		// release is not restarted (the restart skips a marked environment):
		// what the failed step started goes down too, never left running on
		// the restored data.
		forRestore(firstDown(a.project)))
	// A mark that cannot be written even so (markFailed) goes back all the same, said: the
	// release before runs again, and only a later rollback could take the failed one for good.
	s += `if [ "$status" != 0 ]; then
  ` + markFailed + ` || devopsy --say warning "release $id could not be marked failed: a later rollback may make it current" ` + sayRemedies(report.Hint("to keep a rollback off it, remove it:", "devopsy @"+HintAddress(a.t)+" --releases remove $id")) + ` || true
` + failureReport(a.project) + restoreDown + `  if [ -n "$prev" ]; then
    # Killed in the restart, the mark names the release restarted, current. Where current cannot
    # go back (a link on a disk with no free inode), the mark names this one again, rewritten in
    # place, and it is left cut off past its switch, as when Docker does not answer.
    act_mark=$(cat "$base/` + ActivatingFile + `" 2>/dev/null || true)
    printf '%s\t` + ActivatingRestart + `\t%s\t\n' "${prev#releases/}" "$id" >"$base/` + ActivatingFile + `" || true
    make_current "$prev" || {
      printf '%s\n' "$act_mark" >"$base/` + ActivatingFile + `" || true
      devopsy --say error "$failed failed ($status) and current could not go back to ${prev#releases/}: release $id is left as one cut off past its switch" ` + sayRemedies(report.Hint("once the error above this one is fixed, to see how to finish it:", "devopsy @"+HintAddress(a.t)+" --status")) + ` || true
      act_leave
      exit "$status"
    }
    act_prev=${prev#releases/}
    # Its result once its restart ran: cut before, the sweep words it from the restart's mark.
    devopsy --say warning "$failed failed ($status), current is back to ${prev#releases/}"
    # The outcome, said last: the restart's own lines end on a success of its run step.
    failed_end() {
      devopsy --say error "` + a.what() + ` did not stay live: $failed failed ($status)" "$1" ` + sayRemedies(report.Hint("see why:", "devopsy @"+HintAddress(a.t)+" --log $id")) + `
    }
` + a.restartPrevious() + `    if [ -n "$restart_failed" ]; then
      act_result ` + activity.ResultRolledBackDown + ` "$act_fs"
      failed_end "${prev#releases/} is current again, but its restart failed: its services may be down"
    else
      act_result ` + activity.ResultRolledBack + ` "$act_fs"
      failed_end "${prev#releases/} is live again, restarted by its own run step"
    fi
  else
` + firstDown(a.project) + `    rm -f "$base/current"
    act_result ` + activity.ResultNoneLive + ` "$act_fs"
    devopsy --say error "$failed failed ($status), no previous release to go back to"
  fi
  # The activation ended, failed: no cut one (ActivatingFile).
  rm -f "$base/` + ActivatingFile + `"
  exit "$status"
fi
`
	return s
}

// complete is the activation gone through, what follows only reporting when cut.
func (a *activation) complete() string {
	s := byKind(a.kind,
		// Nothing more: the release it replaced stays live, to roll back to.
		forRelease(""),
		// The release it left is marked: never counted toward keep, never rolled back
		// to again, its log kept until pruning takes it.
		forRollback(`: >"$base/$prev/`+RolledBackFile+`"
devopsy --say info "${prev#releases/} is marked rolled back"
`),
		// Its mark and record go once the run step started the set, and what ran on the
		// restored data is recorded then (runStretch). The release it left is never marked
		// rolled back: a rollback after it goes back there.
		forRestore(startedStep(a.t, a.what(), "restored", a.snapStep("restored", `"$snap"`), `rm -f "$base/`+ActivatingFile+`"; exit 1`)+
			`img ran "$base" "$rel" || true
`))
	// The activation went through: what follows (pruning, after steps)
	// resumes or only reports when cut.
	s += `rm -f "$base/` + ActivatingFile + `"
act_ph=done
`
	return s
}

// prune removes what keep no longer counts.
func (a *activation) prune() string {
	s := ""
	// keep: the target's or project's, else the server's, at most its
	// max_keep. Only releases that went live and stayed count: failed ones
	// never ran, a rolled-back one was left, and a rollback skips both. One
	// newer than the oldest release kept stays, with its log; older ones
	// go. A rollback marks the release it left (images.RolledBackFile).
	// A failure here leaves the release live, its end ok with a prune note (actByState).
	s += fmt.Sprintf(`act_ph=prune
k=%d
[ "$k" -gt 0 ] || k=$keep
if [ "$k" -gt "$max_keep" ]; then
  devopsy --say warning "keeping $max_keep releases, this server's max_keep, not $k"
  k=$max_keep
fi
# What pruning removes (images.ToPrune): releases older than the k-th
# live one, current and those still fetching aside.
pruned=$(img to-prune "$base" "$k")
# Removing images needs the server's image lock alone: when another
# release holds it, pruning waits for the next release, directories
# included (one gone without its images would leave tags nothing finds).
if [ -n "$pruned" ]; then
  if image_lock exclusive removing now; then
    # A release whose images Docker could not finish removing stays, for
    # the next pruning.
    img remove-releases --quiet "$base" $pruned || true
    img prune
    image_unlock
  else
    devopsy --say warning "pruning skipped: $il_busy; the next release prunes"
  fi
fi
act_ph=after
`, a.t.Keep)
	return s
}

// afterSteps run once it is live: a failure leaves it so.
func (a *activation) afterSteps() string {
	afterFail := `{ ` + stepFailed("s") + `; act_result ` + activity.ResultLiveStepFailed + ` after; devopsy --say error "an after step failed ($s): it stays live"; exit "$s"; }`
	checkout := ""
	for _, args := range a.p.After {
		checkout += a.step("after", `"$base/current"`, args, afterFail)
	}
	own := inDir(`"$base/current"`, a.steps("after"), afterFail)
	return byKind(a.kind,
		// The checkout's after:.
		forRelease(checkout),
		// Its own, read from its config on the server: its rollback:.
		forRollback(own),
		// Its own steps (stepsWord).
		forRestore(own))
}

// CheckStartFlag [images] is the hidden flag a release's scripts run in a release: what its up
// would start, judged by the server's door as a start is (its vets, or with images the images'
// own labels), nothing started; nothing for a user with Docker of its own.
const CheckStartFlag = "--check-start"

// checkStartCall is the devopsy call of the server's judge (CheckStartFlag) in a script, for
// the compose project projectName, with images the images' own labels: every script asks it
// through here, so none asks it otherwise.
func checkStartCall(projectName string, images bool) string {
	args := []string{CheckStartFlag}
	if images {
		args = append(args, "images")
	}
	return checkCall(projectName, args)
}

// CheckStartAgain is --check-start's exit for a refusal of the moment (a vet's refusal for now,
// the user's keys changed during the check), which the same release may pass later: the restart
// after a failed release then says to try again, never to fix something first, as for its
// LockGaveUpExit, a wait of the door's that ran out.
const CheckStartAgain = 6

// NotLive is not_live <code> [<what failed>|said|checked|told], for a new release that does not go
// live: marked failed, so rollbacks skip it and keep never counts it. Its error is the
// default, naming what failed when given (a step, which says nothing of devopsy's when it
// fails), so a caller that passes nothing fails loud; "said" when the caller's command said
// its own error above, the outcome then an info line, "checked" the same for a check that
// failed with code (said by the check, its result and exit by the code: act_checked); "told"
// when devopsy on the operator's
// side says the outcome (a restore's data step past its first write: restoreOutcome),
// nothing. A first one leaves its environment's directory too: --destroy, or --releases
// remove failed, takes it away. $rel and $id are set.
var NotLive = notLive(`  ! command -v not_live_hook >/dev/null 2>&1 || not_live_hook
  nl_mark=", marked failed"
  `+markFailed+` || nl_mark=", not marked failed but never rolled back to"
`, "release $id not made current: nothing live changed, and the release stays on the server$nl_mark",
	`"release $id not made current ($1)" "nothing live changed, and the release stays on the server$nl_mark"`,
	`"release $id not made current: $2 failed ($1)" "nothing live changed, and the release stays on the server$nl_mark"`)

// markFailed is shell marking the release in $rel failed: its spare renamed (FailedSpareFile),
// else the mark made; its status the mark's, the tool's words said where it fails.
const markFailed = `{ mv -f "$rel/` + FailedSpareFile + `" "$rel/` + FailedFile + `" 2>/dev/null || touch "$rel/` + FailedFile + `"; }`

// NotLiveSaid is not_live's second argument when what failed said its own error,
// NotLiveChecked when that was a check (said too, the activity's result and the exit by its
// code, act_checked), and NotLiveTold when devopsy on the operator's side says the outcome.
const (
	NotLiveSaid    = "said"
	NotLiveChecked = "checked"
	NotLiveTold    = "told"
)

// RollbackNotLive is not_live for a rollback, in NotLive's modes: the release it would
// restore stays as it was. Its error is the default, naming what failed when given (the
// restored release's steps, --release-steps, say none when one fails); "said" when what
// failed said its own, the outcome then info; "told", nothing.
var RollbackNotLive = notLive("", "nothing changed: current is still ${prev#releases/}",
	`"nothing changed: current is still ${prev#releases/}"`,
	`"nothing changed: current is still ${prev#releases/}" "$2 failed ($1)"`)

// notLive is a not_live, its modes the same for every activation: first runs before any, then
// each mode's words, outcome the info line after an error said above (said), err the error
// alone (no second argument) and named the error naming what failed ($2), both --say's
// arguments as shell words. Checked and named set the activity's result (activityHelpers,
// defined before) first, before first and any say: checked by a check's exit, devopsy's own;
// named failed, a step's exit code being the project's, never read as devopsy's own (75, 130),
// its step the third argument when what failed is none of the phase's (else the phase).
func notLive(first, outcome, err, named string) string {
	return `not_live() {
  # The way out says its error whatever fails before it (a mark not written on a full disk):
  # under set -e that write's failure would end the shell, its words the last.
  set +e
  nl_x=$1
  case ${2:-} in
    ` + NotLiveChecked + `) act_checked "$1"; nl_x=$act_cx ;;
    ` + NotLiveSaid + `|` + NotLiveTold + `|'') ;;
    *) act_result failed "${3:-}"; step_rc=$1 ;;
  esac
` + first + `  case ${2:-} in
    ` + NotLiveSaid + `|` + NotLiveChecked + `) ` + saidOutcome(outcome) + ` ;;
    ` + NotLiveTold + `) ;;
    '') devopsy --say error ` + err + ` ;;
    *) devopsy --say error ` + named + ` ;;
  esac
  exit "$nl_x"
}
`
}

// Phases are the remote parts of a release's steps, the checkout's, as
// devopsy arguments: a rollback's and a restore's are read on the server
// (activation.steps).
type Phases struct {
	// Before runs in the current release, before anything changes.
	Before [][]string
	// Prepare runs in the new release before it goes live.
	Prepare [][]string
	// Run runs once it is current. When it fails, current goes back to
	// the previous release, restarted with its own steps (ReleaseStepsFlag).
	Run []string
	// After runs in the current release once it is live.
	After [][]string
}

// RemotePhases are the remote phases of steps.
func RemotePhases(steps *Steps) Phases {
	p := Phases{Run: StepArgs(steps.Run)}
	for _, c := range Commands(steps.Before, true) {
		p.Before = append(p.Before, StepArgs(c))
	}
	for _, c := range steps.Prepare {
		p.Prepare = append(p.Prepare, StepArgs(c))
	}
	for _, c := range Commands(steps.After, true) {
		p.After = append(p.After, StepArgs(c))
	}
	return p
}

// failureReport says, after a failed run or sync, what the release's
// containers were left as, before anything replaces them: the restart of
// the previous release recreates every container whose image or config
// differs, and a failed first release takes them all down (firstDown),
// so their state, health checks and logs would go with them, and --log
// would only say that something failed. It goes where the script's
// output goes, the server's log from the switch on: one detail line per
// container, then, for each one but those running without a failing
// health check (none, or healthy) and those exited or created with 0 (a
// one-shot init's, one never started), its last health checks (Docker
// keeps five) and its last 100 log lines. A restarting container shows
// its last exit code, 0 too when what it runs exits cleanly: still a
// failure. A function, so set -- only changes its own arguments.
func failureReport(projectName string) string {
	ps := devopsyCall(projectName, []string{"--", "--profile", "*", "ps", "-a", "--format", "{{.Name}} {{.Service}} {{.State}} {{.ExitCode}} {{.Health}}"}, false)
	logs := devopsyCall(projectName, []string{"--", "--profile", "*", "logs", "--no-color", "--tail", "100"}, false)
	health := Quote(`{{if .State.Health}}{{range .State.Health.Log}}{{.End.Format "15:04:05"}} exit {{.ExitCode}}: {{json .Output}}{{println}}{{end}}{{end}}`)
	return `  failure_report() {
    fr_ps=$(cd "$base/current" && ` + ps + `) || fr_ps=
    fr_bad= fr_badc=
    set --
    while read -r fr_name fr_svc fr_state fr_code fr_health; do
      [ -n "$fr_svc" ] || continue
      if [ "$fr_state" = running ]; then
        set -- "$@" "$fr_svc: running${fr_health:+, $fr_health}"
        case $fr_health in ''|healthy) continue ;; esac
      else
        set -- "$@" "$fr_svc: $fr_state ($fr_code)"
        case $fr_state:$fr_code in exited:0|created:0) continue ;; esac
      fi
      fr_bad="$fr_bad $fr_svc" fr_badc="$fr_badc $fr_name"
    done <<FR_EOF
$fr_ps
FR_EOF
    [ $# = 0 ] || devopsy --say info "the containers when $failed failed:" "$@" || true
    for fr_c in $fr_badc; do
      fr_h=$(docker inspect -f ` + health + ` "$fr_c" 2>/dev/null) || fr_h=
      [ -z "$fr_h" ] || devopsy --say info "the last health checks of $fr_c:" "$fr_h" || true
    done
    [ -z "$fr_bad" ] || { devopsy --say info "the last logs of$fr_bad:" || true; (cd "$base/current" && ` + logs + ` $fr_bad) || true; }
  }
  failure_report
`
}

// firstDown takes down what a failed first release started (its run step,
// a sync's import), where a later release's restart of the previous one
// would replace it: with nothing current, nothing else would. What they
// were left as went first, into the server's log (failureReport), since
// the down takes it with the containers; volumes and mnt stay, like the
// release's directory. Never a stop: a stopped container with restart:
// always starts again with Docker, and its bind mounts through current,
// gone, would come back as root's directories (prelude refuses a current
// that is one).
func firstDown(projectName string) string {
	return `    (cd "$base/current" && ` + devopsyCall(projectName, []string{"--", "--profile", "*", "down", "--remove-orphans"}, false) + `) || devopsy --say warning "taking down what the release started failed ($?): it may still run"
`
}

// followOutput runs where a script must go on whatever happens to its
// session: right after a release's switch, from where it goes live, or
// fails and brings the previous release back (after the sync, in a
// release that syncs: the sync has its own way through a drop, and its
// copy's lines come through the push), and before a sync's run step. A session
// gone without a signal (CI's -T) kills whatever writes to it next: the
// shell, compose, the switch back halfway. So followOutput ignores PIPE
// first, for every caller, the caller's writes after it too (its
// marker's write to a session gone then fails, never kills the shell),
// and the output goes to the log file of the release in dir (a shell word), $out
// (ServerLogFile, or SnapshotLogFile for a manual take's tars, which hold
// the snapshot lock alone, a followed log of ReleaseLogs whose marker and
// words it writes; appended after a LogSection line; the operator's
// devopsy stops logging at SwitchMarker, which is written even with the
// session gone), both streams in their order,
// and a tail copies it to the session's stderr: only the tail dies with
// it. A tag (time and pid) on the LogSection line and the marker ties
// this part to the session log's anchor. No tail once a sync found
// devopsy gone (sync_gone: stderr is .devopsy-sync.log by then). The
// tail ends once it has copied everything the script wrote: it watches a
// sleeper (--pid), never the shell, which only its parent may reap (a
// zombie is alive to --pid, as to kill -0). The EXIT trap's part (fo_exit,
// run by on_exit) ends and reaps the sleeper and waits for the tail (on
// a -t session the pty hangs up as soon as the shell exits, which cut the
// last lines); a helper that finds the shell gone without its trap
// (killed) ends the sleeper, whoever reaps it then. Each waits for the
// tail at most fo_wait tenths of a second, then kills it: a session that
// stalls must not keep the shell, and its locks, waiting. The tail and
// the helper are killed with SIGKILL: they start while the script ignores
// INT, TERM and HUP (from the fetch to the run step), which they inherit.
// None of the three holds the locks (5, 6, 8, 9: a lock the script drops
// before its run step must go then) nor the sync's answer. Without GNU's
// tail (macOS, in tests), as before.
func followOutput(dir, file string) string {
	l := releaseLog(file)
	if l.Anchor == "" {
		panic("no session follows " + file)
	}
	return `out=` + dir + `/` + file + `
trap '' PIPE
if tail --version >/dev/null 2>&1; then
  ` + logMade(`"$out"`) + `
  ` + proofsKept(`"${out%/*}"`) + `  fo_tag="${fo_tag:-$(date -u '+%Y%m%d%H%M%S').$$}"
  ` + sectionLine(`"$out"`, "$fo_tag") + `
  if [ -z "${sync_gone:-}" ]; then
    fo_off=$(wc -c <"$out")
    fo_wait=50
    # fo_live: $1 runs and is no zombie.
    fo_live() { fo_st=$(sed -n 's/^State:[[:space:]]*//p' /proc/$1/status 2>/dev/null) && [ -n "$fo_st" ] && [ "${fo_st%% *}" != Z ]; }
    # fo_drain: the tail's end once its sleeper is gone, waited for at most fo_wait tenths.
    fo_drain() { fo_n=0; while fo_live $fo_tp && [ $fo_n -lt $fo_wait ]; do sleep 0.1; fo_n=$((fo_n + 1)); done; kill -9 $fo_tp 2>/dev/null || true; }
    sleep infinity </dev/null >/dev/null 2>&1 ` + bgClosed() + ` &
    fo_sl=$!
    tail -c +$((fo_off + 1)) -s 0.2 --pid=$fo_sl -f "$out" </dev/null ` + bgClosed() + ` >&2 &
    fo_tp=$!
    ( while fo_live $$; do sleep 1; done
      kill -9 $fo_sl; fo_drain ) </dev/null >/dev/null 2>&1 ` + bgClosed() + ` &
    fo_hp=$!
    ` + framedLines(SwitchMarker+` `+file+` $fo_tag`) + ` || true
    # fo_end: the part's end, once the tail relayed the rest, in $out alone.
    fo_end() { devopsy --say info "` + l.Part + ` ended at $(date -u '+%Y-%m-%d %H:%M:%S') UTC, exit $1" || true; }
    # fo_exit: on_exit's part (NoExit255), the tail's end once it relayed the rest.
    fo_exit() { kill -9 $fo_hp 2>/dev/null || true; kill -9 $fo_sl 2>/dev/null || true; wait $fo_sl 2>/dev/null || true; fo_drain; wait $fo_tp 2>/dev/null || true; fo_end "$1"; }
  fi
  exec >>"$out" 2>&1
fi
`
}

// ImagesAcceptEnv names, space-separated, the services whose image an
// activation, a sync's holder, an import or a --no-code restore lets
// through the checks against their data's history when they refuse it
// (img check, record, restore, sync-check, sync-done; --check-images
// --restore and the restore's data step): the operator's --accept-image.
const ImagesAcceptEnv = "DEVOPSY_INTERNAL_IMAGES_ACCEPT"

// WatchEnv tells an activation that its stdin stays open for as long as
// the operator's devopsy runs (a pipe it keeps), so EOF there means the
// session is gone: activations are always -T, whose drop sends no
// signal.
const WatchEnv = "DEVOPSY_INTERNAL_WATCH"

// WatchSessionFlag is the hidden devopsy flag that watches a session's
// stdin on the server (watchSession).
const WatchSessionFlag = "--watch-session"

// watchSession starts devopsy --watch-session in the background on the
// session's stdin (only fd 7 reaches it: a background job's stdin is
// /dev/null), and gives every command after it /dev/null as stdin, so
// none can eat or wait on what comes in. With answer (a sync), what
// comes in reaches the script's fd 3 through a fifo: devopsy's go or
// abort, EOF when the session is gone. Armed, the session's end before
// the switch sends SIGTERM to the script's group (the shell leads one
// under sshd; else the shell alone): before the fetch the script just
// ends (its release is pending since the upload), during it fetch_sig's
// trap undoes the fetch, at once rather than at the next write, a build
// later. Taking $ws_armed (the watcher takes it before it signals),
// right before the switch, disarms it: from there on a release finishes
// whatever happens to its session (followOutput). A plain release is
// armed when its stdin is the operator's pipe (WatchEnv: always, from
// devopsy; until October 2026 a -t session was armed on its terminal,
// whose hangup reached the shell alone, which ran its trap only once the
// build ended); with answer (a release that syncs, a sync's holder)
// always, its stdin the answer's pipe. A holder disarms once it holds
// the release lock and the parent's image (waitBeat): past that a
// SIGTERM would stop it halfway through restoring.
func watchSession(answer bool) string {
	args := `"$$"`
	s := `ws_armed="$base/.devopsy-watch.$$"
rm -f "$ws_armed" "$ws_armed.off" "$ws_armed.fired"
`
	if answer {
		// Both ends open before the watcher starts, the read end on fd 3,
		// the write end (5, read-write: it never waits) handed to the
		// watcher and closed here: the watcher is the only writer, so its
		// end is EOF, and no open ever waits for the other side.
		s += `ws_fifo="$base/.devopsy-sync.answer.$$"
rm -f "$ws_fifo"
mkfifo "$ws_fifo"
exec 5<>"$ws_fifo" 3<"$ws_fifo"
rm -f "$ws_fifo"
`
		args += ` --answer-fd 5`
	}
	// With devopsy's heartbeat, a silence is the session gone: a
	// holder's waits longer than the push it answers for.
	beats := QuietBeats
	if answer {
		beats = HolderQuietBeats
	}
	args += ` ${` + HeartbeatEnv + `:+--heartbeat $((` + HeartbeatEnv + ` * ` + strconv.Itoa(beats) + `))}`
	// The operation's activity record, where the script made one (activityHelpers' act_start,
	// before this): the watcher ends it as cancelled when it takes the session for gone.
	args += ` ${act_started:+--record "$act_rec"}`
	// The session's stdin passes on fd 7, free here (the pending file's comes later), every
	// other fd closed for the watcher but a sync's answer's write end (5).
	keep := []int{}
	if answer {
		keep = append(keep, 5)
	}
	// Exec'd from a subshell of its own, its redirections on that subshell: the watcher is the
	// script's child, which it checks before it signals, and the head's devopsy function called
	// in the background with redirections of its own would keep the session's stderr open,
	// saved for after the call, as long as the watcher runs.
	start := `exec 7<&0 </dev/null
( exec devopsy ` + WatchSessionFlag + ` ` + args + ` --armed "$ws_armed" ) <&7 ` + bgClosed(keep...) + ` >/dev/null 2>&1 &
watch_pid=$!
exec 7<&-
`
	if answer {
		start += "exec 5>&-\n"
	}
	if answer {
		return s + `: >"$ws_armed"
` + start
	}
	return s + `if [ -n "${` + WatchEnv + `:-}" ]; then
  : >"$ws_armed"
` + start + `fi
`
}

// partialGuard refuses a release or rollback (then runs refuse) on a
// partial copy from a sync, which nothing runs on: only a sync completes
// it; or on an import that did not complete, with its own ways out. A
// holder that never decided (killed) left its files, settled first. Its
// result, refused, is set before it says why.
func partialGuard(t *Target, projectName, refuse string) string {
	return `if [ -n "$prev" ]; then
` + settleSync(projectName) + `fi
` + markRefusal(t, "nothing changed", syncFixes(t, ReleaseSyncFix(HintAddress(t))), activity.ResultRefused, refuse)
}

// recoverFetch finishes what a release's fetch killed outright left (img
// recover: the release marked failed, what it got bookmarked), under the
// release lock, before anything runs current's images: every script that
// runs or restores them. releaseImages defines img and image_lock.
const recoverFetch = `if ls "$base"/releases/*/` + FetchingFile + ` >/dev/null 2>&1 && image_lock shared restoring; then
  img recover "$base"
  image_unlock
fi
`

// releaseSnapshotSetup is a release's part before its fetch when its
// environment takes release snapshots and something is current: the
// effective keep checked (one would remove the snapshot with its own
// release), the sync and snapshot locks, the check (3: skipped, said),
// the snapshot's id, the snapshot log made (a full disk fails here; the
// server log is made before it, at the fetch's start), and not_live's
// hook, which starts what a stopped pass left stopped.
func releaseSnapshotSetup(t *Target, projectName string, locksHeld bool) string {
	// With locksHeld, the script holds the sync and snapshot locks already, to its end (a
	// restore): none is taken, none given up.
	notLive := `not_live "$wait_rc" ` + NotLiveSaid
	locks := indent(syncLock("", notLive)+snapshotLockOr(false, notLive), "  ")
	unlock := "    exec 6>&- 5>&-\n"
	if locksHeld {
		locks, unlock = "", "    :\n"
	}
	return `rs_id=
if [ -n "$prev" ]; then
  # A release that syncs runs no partialGuard: a killed holder's files are
  # settled (into a mark) before the check reads it.
` + settleSync(projectName) + `  export ` + snapshotEnv(t, t.SnapshotsManual.Keep) + `
  rs_k=` + strconv.Itoa(t.Keep) + `
  [ "$rs_k" -gt 0 ] || rs_k=$keep
  [ "$rs_k" -le "$max_keep" ] || rs_k=$max_keep
  if [ "$rs_k" -le 1 ]; then
    act_result refused
    devopsy --say error "this server keeps 1 release (releases: keep), and a release snapshot goes with the release it belongs to: keep 2 or more, or turn release snapshots off"
    not_live 1 ` + NotLiveSaid + `
  fi
` + locks + `  (umask 077; mkdir -p "$snaps")
` + indent(releaseCheck(`(cd "$base/current" && `+checkCall(projectName, []string{SnapshotStepFlag, "release-check"})+`)`, `not_live "$rs" `+NotLiveChecked), "  ") + `  if [ -n "$rs_id" ]; then
    # A take from here to its detached tar's end, which keeps fd 6: the
    # holding file says so to --snapshots and --status.
    : >"$base/` + SnapshotHoldingFile + `"
    # The snapshot log, which the detached tar writes, made before the stopped pass, as the
    # server log is (fetch).
` + indent(logMadeOr(`"$rel"`, SnapshotLogFile, notLiveLog), "    ") + `    not_live_hook() {
` + indent(settleTaken(projectName), "      ") + `    }
  else
` + unlock + `  fi
fi
`
}

// releaseTarDetached is shell starting a release snapshot's tars ($rs_id's, --snapshot-step
// release-tar) detached from the session, in its own session where setsid exists, its output
// appended to the snapshot log of the release in dir (a shell word, SnapshotLogFile, made before
// with the server log's umask), never its server log: a later session follows that one without
// the snapshot lock (a reload, a sync's run step) and would relay the tar's lines, proven by a
// token not its own. It holds none of the script's descriptors but the snapshot lock's (6), so
// neither a session's end nor its locks wait for it. Its devopsy proves its lines with the
// session's token, kept for its part (proofsKept), and handed in its environment as rs_proof,
// which its shell takes out before it runs anything.
func releaseTarDetached(projectName, dir string) string {
	log := dir + "/" + SnapshotLogFile
	return sectionLine(log, "snapshot.$rs_id") + `
rs_tar="cd \"\$base/current\" && rs_p=\$rs_proof && unset rs_proof && ` + ProofEnv + `=\$rs_p ` + nestedAssign + `COMPOSE_PROJECT_NAME=` + Quote(projectName) + ` exec nice devopsy ` + quoteAll([]string{SnapshotStepFlag, "release-tar"}) + ` \"\$rs_id\" $$"
` + proofsKept(dir) + `if command -v setsid >/dev/null 2>&1; then
  base="$base" rs_id="$rs_id" rs_proof="${` + ProofVar + `:-}" setsid sh -c "$rs_tar" </dev/null >>` + log + ` 2>&1 ` + bgClosed(6) + ` &
else
  base="$base" rs_id="$rs_id" rs_proof="${` + ProofVar + `:-}" sh -c "$rs_tar" </dev/null >>` + log + ` 2>&1 ` + bgClosed(6) + ` &
fi
`
}

// releaseCheck is shell running check (--snapshot-step release-check, as its script runs a
// step) into $rs_id: the next snapshot's id when the release takes one, "" when it takes none
// (SnapshotSkippedExit), refuse run on any other failure.
func releaseCheck(check, refuse string) string {
	return `rs=0
` + check + ` || rs=$?
case $rs in
  0) rs_id=$(devopsy ` + ReleaseIDFlag + ` "$snaps") ;;
  ` + strconv.Itoa(SnapshotSkippedExit) + `) ;;
  *) ` + refuse + ` ;;
esac
`
}

// releaseSnapshotFirstPass starts a release snapshot's first pass (the
// mirror's, when it keeps one) beside the fetch.
func releaseSnapshotFirstPass(projectName string) string {
	return `  rs_pid=
  if [ -n "${rs_id:-}" ]; then
    (cd "$base/current" && ` + devopsyCall(projectName, []string{SnapshotStepFlag, "mirror"}, true) + `) &
    rs_pid=$!
  fi
`
}

// releaseSnapshotStopped, after a release's fetch went through and
// before its disarm (a session gone or a signal still cancels it, the
// services started again through not_live's hook): the first pass waited
// for, the stopped pass, which leaves the services stopped, and the tars
// from the mirror started detached, holding the snapshot lock alone and
// nothing of the session's (its output to the release's snapshot log),
// then the locks this script held for it given up.
func releaseSnapshotStopped(projectName string, locksHeld bool) string {
	unlock := "    exec 6>&- 5>&-\n"
	if locksHeld {
		// Held before the snapshot and past it (a restore, to its data step): kept.
		unlock = ""
	}
	return `  if [ -n "${rs_pid:-}" ]; then
    rs_fp=0
    wait "$rs_pid" || rs_fp=$?
    [ "$fr" -ne 0 ] || [ "$rs_fp" -eq 0 ] || { fr=$rs_fp; act_ph=snapshot; }
  fi
  if [ -n "${rs_id:-}" ]; then
    if [ "$fr" -eq 0 ] && [ -z "$fetch_sig" ]; then
      (cd "$base/current" && ` + devopsyCall(projectName, []string{SnapshotStepFlag, "release-stopped"}, false) + ` "$rs_id" "$base/$prev" "$1") || { fr=$?; act_ph=snapshot; }
      if [ "$fr" -eq 0 ]; then
` + indent(releaseTarDetached(projectName, `"$1"`), "        ") + `      fi
    fi
` + unlock + `  fi
`
}

// settleTaken starts again what a take's stopped pass left stopped (the record's stop and
// snapshot lines) as settleSync does, for a script whose take that is (not_live's hook, a
// --no-code restore's rd_unsnap): a sync's files are none of its business.
func settleTaken(projectName string) string {
	return `if grep -q -e '^snapshot ' -e '^stop ' "$base/` + SyncStateFile + `" 2>/dev/null; then
  (cd "$base/current" && ` + devopsyCall(projectName, []string{"--sync-services", "settle"}, false) + `) || true
fi
`
}

// indent is s with each line that is not empty after pad.
func indent(s, pad string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		if l != "" {
			lines[i] = pad + l
		}
	}
	return strings.Join(lines, "\n")
}

// settleSync settles what a sync's holder or a take killed outright left
// (--sync-services settle: a sync's files become its mark, a take's
// stopped services start), under the release lock, in the current
// release, before anything reads the mark.
func settleSync(projectName string) string {
	return `if ` + settleNeeded + `; then
  (cd "$base/current" && ` + devopsyCall(projectName, []string{"--sync-services", "settle"}, false) + `) || true
fi
`
}

// bgClosed is the redirections that close, for a job a script starts in the background,
// every fd a script holds something on (3 to 9: the answer's fifo, the activity record's lock,
// the sync, snapshot, pending, image and release locks) but keep: a job that outlives the
// script would hold its locks, and what it holds open the script's answer. One list for every
// such job, so a fd a script starts holding is closed for all of them.
// stepOwnCodes is the case pattern of devopsy's own codes the operator reads from a script's exit
// (LockGaveUpExit, LiveServicesDownExit), which a step's exit passed on never ends it with
// (NoExit255). A step's 130 stays: it was interrupted, as devopsy's 130 says.
var stepOwnCodes = strconv.Itoa(LockGaveUpExit) + "|" + strconv.Itoa(LiveServicesDownExit)

// stepFailed is shell reading a step's failed exit into v, kept as the step's (step_rc) for the
// script's exit (NoExit255).
func stepFailed(v string) string { return v + "=$? step_rc=$?" }

func bgClosed(keep ...int) string {
	var r []string
	for fd := 3; fd <= 9; fd++ {
		if !slices.Contains(keep, fd) {
			r = append(r, strconv.Itoa(fd)+">&-")
		}
	}
	return strings.Join(r, " ")
}

// NoExit255 is the EXIT trap of every script that has one, on_exit: the exit status kept off
// 255, ssh's for a connection that failed or was lost (sshLost on the operator's side), so a
// step that exits 255 (drush on a PHP error) ends the script with 254; then its parts, each run
// where the script defined it: what the script adds to its end (act_pre_end: a sync holder's
// step, an --inherit's one line), the activity's end where the script wrote a start (act_end,
// activityHelpers), what goes once the end is written (act_post_end: a destroy's directory of
// records), the server's part's end once followOutput went (fo_exit). Every part has the status
// the script exits with. A step's exit the script passes on (step_rc, stepFailed) that is one of
// devopsy's own codes the operator reads (stepOwnCodes) ends it with 1, the step's code said in
// its words: a run step's 78 would run a rolled-back release's local after steps, its 75 say
// nothing changed.
var NoExit255 = `on_exit() {
  oe_s=$1
  [ "$oe_s" != 255 ] || oe_s=254
  [ "$oe_s" != "${step_rc:-}" ] || case $oe_s in ` + stepOwnCodes + `) oe_s=1 ;; esac
  ! command -v act_pre_end >/dev/null 2>&1 || act_pre_end "$oe_s"
  ! command -v act_end >/dev/null 2>&1 || act_end "$oe_s"
  ! command -v act_post_end >/dev/null 2>&1 || act_post_end "$oe_s"
  ! command -v fo_exit >/dev/null 2>&1 || fo_exit "$oe_s"
  exit "$oe_s"
}
trap 'on_exit $?' EXIT
`

// sectionLine is shell appending a LogSection line, its time and tag (shell words), to the log
// file (a shell word), on a line of its own: a line the part before left unended (a step killed
// mid-line) would otherwise hold it on its tail, and --log would read no section there, the part
// merged into the one before. The last byte is counted by wc, never read by the shell, which
// drops a NUL. A write that fails loses only the heading: never the script's end.
func sectionLine(file, tag string) string {
	return `{ [ ! -s ` + file + ` ] || [ "$(tail -c 1 ` + file + ` | wc -l)" -gt 0 ] || echo; echo "` + LogSection + `$(date -u '+%Y-%m-%d %H:%M:%S') ` + tag + `"; } >>` + file + ` || true`
}

// LogSection starts each activation's part of ServerLogFile, before its
// time (UTC, logTime's layout), where --log puts it among the session's
// lines.
const LogSection = "devopsy-log-section "

// SwitchMarker is the line followOutput prints on the session, proven,
// before its output goes to its log (ServerLogFile, or SnapshotLogFile for
// a take's tars), followed by that log's file name and the part's tag: the
// operator's devopsy takes it out (Call.Run's marks), ends its log with the
// anchor of that log and the tag (ReleaseLog.AnchorLine), and records
// nothing of the session after it, which that log has.
const SwitchMarker = "devopsy-internal-switch"

// LogAnchor is the session's log's line where it stops at SwitchMarker for
// a part of ServerLogFile, followed by the marker's tag: --log puts the
// server's part with that tag (its LogSection line's) after it, so neither
// two machines' clocks nor a part whose session log was never saved decide
// where one goes.
const LogAnchor = report.Prefix + "from here, the server's own log (" + ServerLogFile + "):"

// SnapshotLogAnchor is LogAnchor for a part of SnapshotLogFile (a manual
// take's tars), and the heading --log shows over such a part no anchor
// claims (a release snapshot's).
const SnapshotLogAnchor = report.Prefix + "from here, the snapshot log (" + SnapshotLogFile + "):"
