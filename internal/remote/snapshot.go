package remote

import (
	"cmp"
	"strconv"
	"strings"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/images"
)

// A snapshot is a copy of an environment's data (every service with
// data's entries of mnt and named volumes, as files, whatever its copy
// label), its code and the images that ran on them, taken with its
// services with data stopped for one moment: a directory of its own
// under the environment's snapshots (basePrelude's $snaps), named by
// an id the server picks as it does a release's (ReleaseIDFlag), holding
// one .tar.zst per entry or volume, the manifest, copies of the
// environment's variables and image history, and a copy of the release
// it was taken in (code/ and the files beside it, its images listing,
// whose images it bookmarks as s<id>: images.Set.idOf).
//
// Without a mirror (the default) the tars are written from the stopped
// data, the downtime the time they take. With one (the environment's
// snapshots: {mirror: true}, unless the server's says false), the data
// is copied twice into a mirror that stays, .mirror among the
// environment's snapshots: once while everything runs (most of it,
// inconsistent), once stopped (only what changed since: the downtime);
// the tars are made from the mirror afterwards, nobody waiting. Only a
// directory renamed into place is a snapshot.
const (
	// SnapshotStepFlag is the hidden flag a snapshot's scripts call, in
	// the current release, for each of their steps (runSnapshotStep).
	SnapshotStepFlag = "--snapshot-step"
	// SnapshotLockFile, in $base, is held by whatever writes the mirror
	// or a snapshot's directory: a take's first pass and its tar, its
	// stopped pass too (with the release and sync locks), a removal. One
	// order everywhere: release lock, sync lock, snapshot lock, image
	// lock, none waited for while a later one is held.
	SnapshotLockFile = ".devopsy-snapshot.lock"
	// SnapshotHoldingFile, in $base, says a take holds the snapshot
	// lock: only with the lock busy (flock -n failing), never alone.
	SnapshotHoldingFile = ".devopsy-snapshot.holding"
	// SnapshotMirror is the mirror's directory among the environment's
	// snapshots (under the snapshot root): mnt/ and volumes/, root's. Only
	// an environment with snapshots: {mirror: true} keeps one.
	SnapshotMirror = ".mirror"
	// SnapshotComplete, in the mirror, names the snapshot whose stopped
	// pass completed it: a holder of the snapshot lock finding that
	// snapshot's .tmp finishes its tars from the mirror.
	SnapshotComplete = ".devopsy-complete"
	// SnapshotManifest is a snapshot's manifest (SnapshotFormat first),
	// images' too: a rollback's refusal names a release snapshot.
	SnapshotManifest = images.SnapshotManifest
	// SnapshotFormat is the manifest's format: a restore refuses one it
	// does not know, naming the upgrade.
	SnapshotFormat = "1"
	// SnapshotData holds a snapshot's tars, mnt.<entry>.tar.zst and
	// volume.<key>.tar.zst, and its copies of the environment's
	// shared/.env (shared.env), shared/inherit.env (inherit.env) and
	// image history (data-images).
	SnapshotData = "data"
)

// snapshotLock takes the snapshot lock (fd 6) for anything but a take,
// and removes a take's holding file a take killed outright left, so
// --status never says a snapshot is taken while another holds it.
func snapshotLock(stdin bool) string { return snapshotLockOr(stdin, "") }

// snapshotLockOr is snapshotLock running timeout when the wait ends ("" for lockWait's exit).
func snapshotLockOr(shared bool, timeout string) string {
	return `exec 6>"$base/` + SnapshotLockFile + `"
` + lockWaitOr(6, activity.LockSnapshot, shared, "a snapshot of ${env_on:-$base}", cmp.Or(timeout, lockGaveUpExit)) + `
rm -f "$base/` + SnapshotHoldingFile + `"
`
}

// syncLock takes the environment's sync lock (fd 5, SyncLockFile), exclusive, as lockWaitOr
// waits for what (its holders: "a sync or an export from ${env_on:-$base}" for the syncs into
// and from it), running timeout when the wait ends ("" for lockWait's exit). The locks go in
// one order everywhere: the release lock, then this, then the snapshot lock (snapshotLock),
// then the images' (image_lock).
func syncLock(what, timeout string) string {
	return `exec 5>"$base/` + SyncLockFile + `"
` + lockWaitOr(5, activity.LockSync, false, cmp.Or(what, syncLockHolders), cmp.Or(timeout, lockGaveUpExit)) + "\n"
}

// syncLockHolders is what syncLock waits for by default.
const syncLockHolders = "a sync or an export from ${env_on:-$base}"

// SnapshotScript takes a manual snapshot of t's current release, keeping
// keep of them (at most the server's snapshot max_keep). One session:
// watched as an activation is (WatchEnv), so before the end of its
// stopped pass a session gone or a signal cancels it, the services
// started again; past it, it finishes on its own, its output in the
// current release's snapshot log (SnapshotLogFile, followOutput,
// SwitchMarker), the session following it: its tars hold the snapshot
// lock alone, which guards that log, never the server's, which a reload
// meanwhile follows.
//
// In order: the first pass into the mirror under the snapshot lock
// alone (the release lock dropped, so no release waits minutes); then
// the release lock, the sync lock (fd 5: a push or an export from this
// environment stops the same services) and the snapshot lock again, the
// mark checked, the snapshot log made (its failure stops nothing), the
// id, the stopped pass (devopsy stops every service
// with data and its dependents, copies what changed, starts them, and
// writes the snapshot's manifest and code); then the release and sync
// locks go, and the tars are made under the snapshot lock alone.
func SnapshotScript(t *Target, projectName string, keep int) string {
	// A step, its word and then shell words as they are ("$id"). Up to
	// the stopped pass's end each runs in the background, the script
	// waiting: a signal the watcher sends the script alone (it leads no
	// group outside sshd) reaches the step, which starts the services
	// again.
	call := func(word string, shellArgs []string, exec bool) string {
		s := devopsyCall(projectName, []string{SnapshotStepFlag, word}, exec)
		for _, a := range shellArgs {
			s += " " + a
		}
		return s
	}
	// Each step in the release current is when it starts: a release may
	// switch current while the first pass runs, with no lock held. Its
	// phase is its word (act_ph), and a checked one's call carries
	// CheckCodesEnv, as checkCall's, its failure ending the take by its
	// kind (act_checked).
	stepOf := func(word string, checked bool, shellArgs ...string) string {
		c := call(word, shellArgs, true)
		fails := `[ "$sb" = 0 ] || exit "$sb"`
		if checked {
			c = proofAssign + CheckCodesEnv + "=1 " + strings.TrimPrefix(c, proofAssign)
			fails = `[ "$sb" = 0 ] || { ` + actChecked(`"$sb"`) + `; }`
		}
		return `act_ph=` + word + `
( cd "$base/current" && ` + c + ` ) &
sb_pid=$!
trap 'kill -TERM "$sb_pid" 2>/dev/null || true' INT TERM HUP
sb=0
wait "$sb_pid" || sb=$?
while kill -0 "$sb_pid" 2>/dev/null; do sb=0; wait "$sb_pid" || sb=$?; done
trap - INT TERM HUP
` + fails
	}
	step := func(word string, shellArgs ...string) string { return stepOf(word, false, shellArgs...) }
	snapLock := `exec 6>"$base/` + SnapshotLockFile + `"
` + lockWait(6, activity.LockSnapshot, false, "another snapshot of ${env_on:-$base}") + `
: >"$base/` + SnapshotHoldingFile + `"
`
	s := "set -eu\n" + basePrelude(t, activity.KindSnapshot) + "exec 1>&2\n" + NoExit255
	s += `[ -L "$base/current" ] || { devopsy --say error "$base has no current release" ` + releaseFirst(t, "") + `; exit 1; }
`
	// Its operation starts before its watcher and its locks, so a lock given up is busy; its
	// release is known once it holds them, its id once it is given.
	s += activityHelpers(activity.KindSnapshot, t.Path) + "act_start\n"
	s += watchSession(false)
	s += "export " + snapshotEnv(t, keep) + `
umask 077
mkdir -p "$snaps"
cd "$base/current"
`
	refuse := markRefusal(t, "no snapshot taken", `"a snapshot of it would restore as complete" `+syncFixes(t), activity.ResultRefused, "exit 1")
	s += refuse + snapLock + step("leftovers", `"$act_rec"`) + "\n" + stepOf("check", true) + "\n" + step("mirror") + "\nexec 6>&-\n"
	s += releaseLock(false, false) + syncLock("", "") + settleSync(projectName) + snapLock + refuse
	s += `cur=$(readlink "$base/current"); cur=${cur%/` + CodeDir + `}
act_set release "${cur#releases/}"
` + logMadeOr(`"$base/$cur"`, SnapshotLogFile, refusedSaying("no snapshot taken")) + `id=$(devopsy ` + ReleaseIDFlag + ` "$snaps")
act_set snapshot "$id"
devopsy --say info "taking snapshot $id of ${cur#releases/}"
` + timerStart(SnapshotSinceEnv) + `export ` + SnapshotSinceEnv + `
` + strings.Replace(step("stopped", `"$id"`, `"$base/$cur"`), `[ "$sb" = 0 ] || exit "$sb"`, `if `+wasKilled("sb")+`; then
  # Killed outright (SIGKILL, the OOM killer): what it stopped starts
  # again now, under the locks it held, rather than at the next settle.
  set +e
  `+strings.TrimSpace(strings.ReplaceAll(settleSync(projectName), "\n", "\n  "))+`
  `+killedLine("sb", "during the stopped pass of snapshot $id", "its services started again, and the next snapshot here finishes or removes it", "")+`fi
[ "$sb" = 0 ] || exit "$sb"`, 1) + `
# Past the stopped pass the snapshot is consistent in the mirror: it
# finishes on its own, whatever happens to the session, once the session
# answered the pass's end (waitBeat), so an operator who never heard it
# never sees it land. A session gone first (the watcher's fired file) is
# cancelled, its manifest dropped: the next snapshot here removes what it
# left, never finishing it. A
# write to a session gone fails rather than ending the shell. The release
# and sync locks are held through the wait, as every beat's: a release
# meanwhile could prune the release this take is in, its log's place.
trap '' INT TERM HUP PIPE
if [ -n "${watch_pid:-}" ]; then
` + waitBeat(`{ act_result cancelled; rm -f "$snaps/$id.tmp/`+SnapshotManifest+`"; devopsy --say error "the session ended: snapshot $id was not taken, and the services it stopped were started again" "the next snapshot taken here removes what it left on disk" || true; exit 1; }`) + `fi
exec 9>&- 5>&-
fo_tag="snapshot.$id"
act_ph=tar
` + followOutput(`"$base/$cur"`, SnapshotLogFile) + call("tar", []string{`"$id"`}, false) + "\n"
	return s
}

// SnapshotKeepEnv is how many manual snapshots a take keeps: its
// environment's snapshots: manual keep, which the server's devopsy caps
// by its own max_keep.
const SnapshotKeepEnv = "DEVOPSY_INTERNAL_SNAPSHOT_KEEP"

// snapshotEnv is the variables a take or a release with snapshots
// exports: how many of each kind stay and whether it keeps a mirror.
func snapshotEnv(t *Target, keep int) string {
	return SnapshotKeepEnv + "=" + strconv.Itoa(keep) + " " + SnapshotReleaseKeepEnv + "=" + strconv.Itoa(t.SnapshotsRelease.Keep) + " " + SnapshotMirrorEnv + "=" + map[bool]string{true: "1", false: "0"}[t.SnapshotsMirror]
}

// SnapshotSinceEnv is a take's clock (timerStart), started by its script
// and read by the step that says it is taken: a process of its own, and
// the take's first pass is another.
const SnapshotSinceEnv = "DEVOPSY_INTERNAL_SNAPSHOT_SINCE"

// RestoreSnapshotEnv names a restore's own release snapshot (taken right
// before, in the same session), whose stopped services its data step keeps
// down and owns from its mark.
const RestoreSnapshotEnv = "DEVOPSY_INTERNAL_RESTORE_SNAPSHOT"

// HeldStopsEnv says the record's stop lines are held by a live
// operation, so a settle inside it leaves them down: an activation once
// release-record live made its release snapshot's lines stop lines (the
// sync of a release that syncs settles, its run step starts them), and
// every data hook, whose devopsy --export or --import would otherwise
// start what its operation stopped (review round 7).
const HeldStopsEnv = "DEVOPSY_INTERNAL_HELD_STOPS"

// SnapshotReleaseKeepEnv is how many release snapshots a pruning keeps
// (KeepAll: every one whose release is kept), sent by the operator from
// the environment's snapshots: {release: {keep}}.
const SnapshotReleaseKeepEnv = "DEVOPSY_INTERNAL_SNAPSHOT_RELEASE_KEEP"

// SnapshotMirrorEnv is 1 when a take's environment asks for a mirror
// (snapshots: {mirror: true}), sent by the operator as its keep is; the
// server's snapshots: {mirror: false} still wins.
const SnapshotMirrorEnv = "DEVOPSY_INTERNAL_SNAPSHOT_MIRROR"

// IncompleteRestore is the mark's code for a restore that did not
// complete, its From the snapshot's id: that snapshot cannot be removed
// meanwhile, by hand or by keep.
const IncompleteRestore = "restore"

// SnapshotsScript lists t's snapshots (--snapshot-step list), one line
// each, tab separated: id, kind, the release it holds, when it was
// taken, its size in bytes, and its state ("" taken, "in progress",
// "incomplete"). Read-only: no lock.
func SnapshotsScript(t *Target, projectName string) string {
	return "set -eu\n" + basePrelude(t, "--snapshots") + `[ -d "$snaps" ] || exit 0
cd "$base/current" 2>/dev/null || cd "$base"
` + devopsyCall(projectName, []string{SnapshotStepFlag, "list"}, true) + "\n"
}

// RestoreLookScript runs, before a restore's question, the look at what decides whether
// restoring snapshot id will work (--snapshot-step restore-look), in t's current release,
// under the snapshot lock as every check of a snapshot's tars (their containers are named
// for the snapshot), never waiting for it: nothing for an environment with none, a
// snapshot not there (the restore refuses both) or a lock held (the restore looks itself).
// It exits 0 only when the look completed, and RestoreLookSaidExit when it said what it says
// first (the snapshot's source, the .env difference) and could not look at the rest. envOnly
// says those two alone, which reads no tar: no lock.
func RestoreLookScript(t *Target, projectName, id string, withEnv, noCode, envOnly bool) string {
	args := []string{SnapshotStepFlag, "restore-look"}
	lock := `exec 6>"$base/` + SnapshotLockFile + `"
` + lockNow(6, "") + ` || exit 1
`
	if envOnly {
		lock = ""
	}
	return "set -eu\n" + basePrelude(t, "") + `snap="$snaps"/` + Quote(id) + `
[ -d "$snap" ] || exit 1
cd "$base/current" 2>/dev/null || exit 1
` + lock + devopsyCall(projectName, args, true) + ` "$snap"` + map[bool]string{true: " with-env"}[withEnv] + map[bool]string{true: " no-code"}[noCode] + map[bool]string{true: " env"}[envOnly] + "\n"
}

// RestoreLookSaidExit is --snapshot-step restore-look's exit when it said what a restore says
// of its snapshot before anything stops and could not look at its data: the restore says the
// first no more (RestoreSaidEnv). Between devopsy's pieces only.
const RestoreLookSaidExit = 3

// SnapshotsRemoveScript removes t's snapshots ids, under the snapshot
// lock (waited for, as is the server's image lock): each with its
// bookmarks, the images only it held freed as a release's removal does.
// A snapshot a restore's mark names stays.
func SnapshotsRemoveScript(t *Target, projectName string, ids []string) string {
	return "set -eu\n" + basePrelude(t, activity.KindSnapshotRemove) + `[ -d "$snaps" ] || { devopsy --say error "$base has no snapshots"; exit 1; }
[ -L "$base/current" ] || { devopsy --say error "$base has no current release"; exit 1; }
` + snapshotLock(false) + `cd "$base/current"
` + devopsyCall(projectName, append([]string{SnapshotStepFlag, "remove"}, ids...), true) + "\n"
}

// RestoreDataScript restores the data of t's snapshot r.Snapshot under
// the current release (--no-code): never an activation, with no release
// to make, fail or switch back to. In order: the watcher, the release,
// sync and snapshot locks, the checks (the current labels fit the
// snapshot's manifest, the tars whole), the disarm (a session gone up to
// it cancels, nothing changed), the data step as a full restore's, then
// the deployed run step again, its output in the current release's
// server log, as a sync's.
func RestoreDataScript(t *Target, projectName string, r *RestoreOptions) string {
	// Its steps are checks (check-fit, check-tars, release-check), whose refusal's code it
	// reads, or no check, which never exits it.
	step := func(word string, args ...string) string {
		return "(cd \"$base/current\" && " + checkCall(projectName, []string{SnapshotStepFlag, word}) + " " + strings.Join(args, " ") + ")"
	}
	s := prelude(t, activity.KindRestoreData, false) + "exec 1>&2\n" + NoExit255
	// Current read once, the release lock held: nothing changes it before the restore's end.
	s += activityHelpers(activity.KindRestoreData, t.Path) + `cur=$(readlink "$base/current" 2>/dev/null) || cur=
cur=${cur%/` + CodeDir + `}
act_start --snapshot ` + Quote(r.Snapshot) + ` ${cur:+--release "${cur#releases/}"}
[ -L "$base/current" ] || { act_result refused; devopsy --say error "$base has no current release: release it first, then restore"; exit 1; }
snap="$snaps"/` + Quote(r.Snapshot) + `
[ -f "$snap/` + SnapshotManifest + `" ] || { act_result refused; devopsy --say error "$base has no snapshot ` + inDQ(r.Snapshot) + `"; exit 1; }
export ` + RestoreByEnv + `=` + Quote(r.By)
	if r.WithEnv {
		s += " " + RestoreEnvEnv + "=1"
	}
	s += `
` + watchSession(false) + syncLock("", "") + settleSync(projectName) + snapshotLock(false) + wipingRefusal(t, "nothing changed", activity.ResultRefused, "exit 1") + releaseImages(projectName, t) + recoverFetch + `devopsy --say info "restoring snapshot ` + inDQ(r.Snapshot) + `'s data under ${cur#releases/}"
` + restoreSays(projectName, r.WithEnv, true) + timerStart("restore_t") + step("check-fit", `"$snap"`) + ` || { ` + actChecked("$?") + `; }
` + step("check-tars", `"$snap"`) + ` || { ` + actChecked("$?") + `; }
`
	// Its run step starts the current release's images on the variables
	// it leaves: with --with-env, the snapshot's. And the current
	// release's data services must take the snapshot's data (--restore:
	// against the snapshot's history), --accept-image letting a refused
	// one through, here and in the data step (exported for both).
	env := ""
	if r.WithEnv {
		env = DotenvPendingEnv + `="$snap/` + SnapshotData + `/shared.env" ` + InheritPendingEnv + `="$snap/` + SnapshotData + `/inherit.env" `
	}
	// A refusal's fix runs it again as the operator did, --with-env
	// included (review: it named the restore without it).
	again := "--snapshots restore " + r.Snapshot + " --no-code"
	if r.WithEnv {
		again += " --with-env"
	}
	s += `[ -z "${` + ImagesAcceptEnv + `:-}" ] || export ` + ImagesAcceptEnv + `
` + startChecks(projectName, true, env, `{ act_checked $?; `+saidOutcome("nothing restored")+`; exit "$act_cx"; }`, "--restore", r.Snapshot, "--again", again)
	// Its server log, which it writes past its point of no return (followOutput), made before
	// anything stops, as the snapshot log its release snapshot writes is.
	s += logMadeOr(`"$base/$cur"`, ServerLogFile, refusedSaying("nothing restored"))
	// With release snapshots on, the data it replaces first, as a
	// release's: what it stops stays down for the data step, and anything
	// that ends this before it starts them again (rd_unsnap).
	unsnap := ""
	if t.SnapshotsRelease.Enabled {
		s += `export ` + snapshotEnv(t, t.SnapshotsManual.Keep) + `
rs_id=
` + releaseCheck(step("release-check"), actChecked(`"$rs"`)) + `rd_unsnap() {
` + indent(settleTaken(projectName), "  ") + `}
if [ -n "$rs_id" ]; then
  # A take from here to its detached tar's end (fd 6): the holding file
  # says so to --snapshots and --status, as a release's does.
  : >"$base/` + SnapshotHoldingFile + `"
  # A signal or the watcher's (the session gone) ends a step, never the
  # shell: what the stopped pass left stopped starts again.
  rd_sig=
  trap 'rd_sig=1' INT TERM HUP
  # A pass that failed under a signal was interrupted, not failed: cancelled.
  rd_failed() { if [ -n "$rd_sig" ]; then act_result cancelled; else act_result failed snapshot; fi; }
` + indent(logMadeOr(`"$base/$cur"`, SnapshotLogFile, refusedSaying("nothing restored")), "  ") + `  ` + step("mirror") + ` || { rd_failed; rd_unsnap; exit 1; }
  [ -z "$rd_sig" ] || { devopsy --say error "interrupted: nothing restored" || true; exit 130; }
  ` + step("release-stopped", `"$rs_id"`, `"$base/$cur"`, `"$base/$cur"`) + ` || { rd_failed; rd_unsnap; exit 1; }
  [ -z "$rd_sig" ] || { rd_unsnap; devopsy --say error "interrupted: nothing restored, the services started again" || true; exit 130; }
` + indent(releaseTarDetached(projectName, `"$base/$cur"`), "  ") + `fi
`
		unsnap = "rd_unsnap; "
	}
	s += `if [ -n "${watch_pid:-}" ]; then
` + waitBeat(`{ act_result cancelled; `+unsnap+`devopsy --say error "the session ended: nothing restored"; exit 1; }`) + `fi
trap '' INT TERM HUP
# From here it goes on whatever happens to the session: the output to the
# current release's server log, which the session follows.
` + followOutput(`"$base/$cur"`, ServerLogFile) + `[ -z "${rs_id:-}" ] || export ` + RestoreSnapshotEnv + `="$rs_id"
` + step("restore-data", `"$snap"`, `"$base/$cur"`, "no-code") + ` || {
  rd_status=$?
  set +e
  act_result failed data
` + killedSays(t, projectName, "rd_status", "nothing restored") + `  ` + unsnap + `exit 1
}
` + sayTook("restore_t", `"snapshot `+inDQ(r.Snapshot)+`'s data restored"`) + `exec 6>&- 5>&-
rs=0
(cd "$base/current" && ` + devopsyCall(projectName, []string{"--release-steps", "release", "run"}, false) + `) || rs=$?
if [ "$rs" = 0 ]; then
  ` + step("restored", `"$snap"`) + ` || act_left_down $? || { rs=1; act_result ` + activity.ResultLiveStepFailed + ` restored; }
  # Once restored started the set on the images it holds: a data service
  # the run step left as it was still ran the replaced data (ActivateScript).
  [ "$rs" != 0 ] || img ran "$base" "$base/$cur" || true
  # An activation cut off past its switch has had its run step now, the
  # one it skipped (clearCut).
  if [ "$rs" = 0 ]; then
` + clearCut(`"${cur#releases/}"`) + `  fi
else
  act_result failed run
` + firstDown(projectName) + `  rd_snapshot=` + Quote(r.Snapshot) + `
  devopsy --say error "the run step failed ($rs): what it started is down, the restore stays marked" ` + restoreFixes(t, "rd_snapshot") + ` || true
fi
` + leftDownEnd(t, "the restore of snapshot "+inDQ(r.Snapshot)+" went through", 1) + `exit "$rs"
`
	return s
}

// SnapshotExportScript writes t's snapshot id as one tar on stdout, its
// only output there (the snapshot's directory: its tars, manifest, code
// and copies of the environment's variables). It holds the snapshot's
// own directory locked, shared (fd 7, fd 4 being its activity record's),
// taken under the environment's snapshot lock and kept to its end, that
// lock given up before the tar: a removal or a pruning, holding the
// environment's lock, skips a snapshot it finds locked
// (removeSnapshotDir), and nothing else waits for an export, which may
// take as long as its pipe (an upload to a bucket; review: takes and
// releases with release snapshots waited 10 minutes for one, then
// failed). Its operation (snapshot-export) starts once it holds the lock;
// the tar runs without exec, so its end is written: cancelled where its
// reader went (a signal's exit), failed else.
func SnapshotExportScript(t *Target, id string) string {
	return "set -eu\n" + basePrelude(t, activity.KindSnapshotExport) + NoExit255 + snapshotLock(true) + activityHelpers(activity.KindSnapshotExport, t.Path) + `act_start --snapshot ` + Quote(id) + `
[ -f "$snaps"/` + Quote(id) + `/` + SnapshotManifest + ` ] || { act_result refused; devopsy --say error "$base has no snapshot ` + inDQ(id) + `"; exit 1; }
exec 7<"$snaps"/` + Quote(id) + `
flock -s 7
exec 6>&-
act_ph=tar
se_x=0
tar -C "$snaps" -cf - ` + Quote(id) + ` || se_x=$?
case $se_x in
  0) ;;
  129|130|141|143) act_result cancelled ;;
  *) act_result failed tar ;;
esac
exit "$se_x"
`
}

// SnapshotImportScript stores the snapshot tar on stdin (one
// SnapshotExportScript wrote, from this environment on this server or
// another) as one of t's, under a new id: once the server holds the
// snapshot lock (LockedMarker, then the data through --stdin-guard),
// extracted into a .import directory, checked whole as a restore checks
// its tars (--snapshot-step imported), renamed into place. It needs a
// current release, as a restore does: on a new server, release first. Its
// operation (snapshot-import) starts once it holds the lock, the new id
// set once imported prints it; a stream cut before its end-of-archive
// blocks (SnapshotReceiveCutExit: a session gone, during the gate too,
// which takes no ack) is cancelled, nothing stored; a refusal of
// imported's checks refused; anything else failed.
func SnapshotImportScript(t *Target, projectName string) string {
	return "set -eu\n" + basePrelude(t, activity.KindSnapshotImport) + NoExit255 + `[ -L "$base/current" ] || { devopsy --say error "$base has no current release" ` + releaseFirst(t, "release it first, then import the snapshot and restore it (--with-env brings its shared/.env back):") + `; exit 1; }
umask 077
mkdir -p "$snaps"
` + snapshotLock(false) + activityHelpers(activity.KindSnapshotImport, t.Path) + `act_start
act_ph=receive
` + lockedGate(false, "") + `tmp="$snaps/.import.$$"
rm -rf "$tmp"
mkdir -p "$tmp"
si_x=0
devopsy ` + StdinGuardFlag + ` | (cd "$base/current" && ` + devopsyCall(projectName, []string{SnapshotStepFlag, "receive"}, false) + ` "$tmp") || si_x=$?
case $si_x in
  0) ;;
  ` + strconv.Itoa(SnapshotReceiveCutExit) + `) act_result cancelled; rm -rf "$tmp"; exit 1 ;;
  *) act_result failed receive; rm -rf "$tmp"; exit 1 ;;
esac
act_ph=imported
si_id=$(cd "$base/current" && ` + checkCall(projectName, []string{SnapshotStepFlag, "imported"}) + ` "$tmp") || { si_x=$?; rm -rf "$tmp"; ` + actChecked(`"$si_x"`) + `; }
act_set snapshot "$si_id"
`
}
