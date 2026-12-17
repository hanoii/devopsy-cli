package remote

import (
	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// What removes an environment, lists a project's environments, and asks the server about an
// instance, a role and what a removal left.

// DestroyScript removes an environment, under its release lock: devopsy
// --destroy-data in its current release, else its newest one (a first
// release whose run step failed left shared/mnt without current): the
// release's own destroy step, maybe none, then compose down with volumes and built
// images, and shared/mnt emptied as root; then every release's images
// (img remove, under the server's image lock, taken
// before anything goes: compose's down removes images too); then the
// directory. A failure before the removal removes nothing.
//
// Its operation (destroy) keeps its record beside server.yaml (--activity-write records), since
// the environment's directory goes with whatever is in it; a destroy killed outright is swept
// as cut by whatever takes the release lock next (heldAlone), or by the next destroy where no
// environment is left to lock, worded by where it was (destroyAt in cmd/devopsy); the directory
// goes too once its end is written (act_post_end), when empty. Refusals before its locks are
// refused, a lock given up busy, the gate's session gone cancelled, any other failure before
// the gate failed with no step (it took nothing down); past the gate (its record's at set,
// which a sweep of its cut reads) anything but its end is failed, in its phase (data, images,
// remove, snapshots, uid), never cancelled: what it took down may be gone. With no environment
// it removes what is left of one (moved aside, its snapshots elsewhere) at removing, then frees
// its uid at removed; an environment made again by then (a release since) keeps its uid, the
// destroy's end ok at made-again.
func DestroyScript(t *Target, projectName string) string {
	// The uid claim goes last, once the environment is gone, and with nothing left of it too, so
	// a cut destroy's rerun frees it. An environment made again meanwhile (a release since, once
	// the directory went) has the uid for its own: the destroy's work is done, and it is left.
	free := `act_ph=uid
if [ -e "$base" ]; then
  act_at=` + activity.AtMadeAgain + `
  devopsy --say warning "$base was made again while this destroy ran, a release since: it keeps its uid" ` + sayRemedies(report.Hint("to see what runs there now:", "devopsy @"+HintAddress(t)+" --status")) + ` || :
else
  devopsy ` + FreeUIDsFlag + ` "$base" || { devopsy --say error "the uid of $base is not freed: its --destroy frees it when run again"; exit 1; }
fi
`
	// The environment's snapshots outside its directory (the server's snapshot root), removed
	// before its record says removed: a destroy again, finding no environment, removes them too.
	snapsGo := `act_ph=snapshots
case "$snaps" in
  "$base"/*) ;;
  *) [ ! -e "$snaps" ] || rm -rf "$snaps" || { devopsy --say error "could not remove $snaps"; exit 1; } ;;
esac
`
	return "set -eu\n" + basePrelude(t, activity.KindDestroy) + NoExit255 + `act_dir=$(
  ` + activityWrite + ` records --env ` + Quote(t.Path) + ` --pid "$$" 4>&- </dev/null 2>/dev/null
) || act_dir=
` + activityHelpersIn(activity.KindDestroy, t.Path, `"$act_dir"`) + `act_post_end() { [ -z "$act_dir" ] || rmdir "$act_dir" 2>/dev/null || true; }
act_start
` + untilAckGate + `if [ ! -d "$base" ]; then
  # No environment to lock: what a destroy cut off left of it is settled here, before what it
  # left moved aside goes, which the sweep reads for where it was cut.
  ` + indent(ActivitySweep, "  ") + `  # A part of $base's path under the root that is a link to no directory
  # is a disk not mounted, its environment back once it is: nothing is
  # freed. Anything else not there (containers of the name included: a
  # cut destroy's rerun, an environment removed by hand) is nothing at it.
  d_rel=${base#"$root"/}
  d_at=$root
  while [ -n "$d_rel" ]; do
    d_at="$d_at/${d_rel%%/*}"
    case $d_rel in */*) d_rel=${d_rel#*/} ;; *) d_rel= ;; esac
    if [ -L "$d_at" ] && [ ! -d "$d_at" ]; then
      act_result refused
      devopsy --say error "$base is not there: $d_at links to no directory, a disk not mounted perhaps: nothing freed" "$d_at -> $(readlink "$d_at" || :)" ` + sayRemedies(report.Fix("mount the disk it is on, then run it again:", "devopsy @"+HintAddress(t)+" --destroy")) + `
      exit 1
    fi
    [ -d "$d_at" ] || break
  done
  # What is left of it goes now: what a cut destroy left moved aside, its snapshots elsewhere.
  act_set at ` + activity.AtRemoving + `
  ` + indent(removeMoved, "  ") + indent(snapsGo, "  ") + `  devopsy --say info "nothing at $base" || :
  act_set at ` + activity.AtRemoved + `
  ` + indent(free, "  ") + `  exit 0
fi
if [ "$base" = "$root" ] || [ "$base" = / ]; then
  act_result refused
  devopsy --say error "refusing to remove $base"
  exit 1
fi
if ` + plainDir + `; then
  act_result refused
  devopsy --say error "$base is a plain devopsy directory, not an environment with releases: remove it by hand"
  exit 1
fi
` + releaseLock(false, false) + removeMoved + syncLock("", "") + snapshotLock(false) + releaseImages(projectName, t) + `image_lock exclusive removing || { il_rc=$?; ` + saidOutcome("$base stays as it was") + `; exit "$il_rc"; }
` + lockedGate(true, "image_unlock; act_result cancelled; ") + `# Past the gate, what it took down may be gone: anything but its end is failed, in its phase.
act_result failed
act_set at ` + activity.AtDestroying + `
act_ph=data
img recover "$base"
dir=
if [ -d "$base/current" ]; then
  dir="$base/current"
else
  last=$(` + newestRelease + `)
  [ -z "$last" ] || dir="$base/releases/$last/` + CodeDir + `"
fi
if [ -n "$dir" ]; then
  (cd "$dir" && ` + devopsyCall(projectName, []string{"--destroy-data"}, false) + `) || {
    s=$?; image_unlock
    # Killed (SIGKILL, the OOM killer), it said nothing of where it was.
    if ` + wasKilled("s") + `; then
      ` + killedLine("s", "", "$base is not removed, and the destroy may have stopped halfway, its containers and volumes perhaps gone", "devopsy @"+HintAddress(t)+" --destroy") + `    else
      devopsy --say error "$base is not removed" || true
    fi
    exit "$s"
  }
else
  devopsy --say info "no release: nothing to take down"
fi
d_fail=
act_ph=images
# Its snapshots' bookmarks too, wherever the snapshot root puts them, in
# the same call: it says once what all of them kept and removed.
set -- "$base"/releases/*
for d in "$snaps"/*; do
  [ ! -d "$d" ] || set -- "$@" "$d"
done
img remove "$@" || d_fail=1
img prune
image_unlock
if [ -n "$d_fail" ]; then
  devopsy --say error "$base stays: its images are not all removed" ` + sayRemedies(report.Fix("run it again:", "devopsy @"+HintAddress(t)+" --destroy")) + `
  exit 1
fi
cd /
act_ph=remove
act_set at ` + activity.AtRemoving + `
` + removeBase + ` || {
  devopsy --say error "could not remove everything in $base"
  exit 1
}
` + snapsGo + `act_set at ` + activity.AtRemoved + `
` + free + `act_result ok
devopsy --say info "removed $base"
`
}

// EnvironmentsScript prints the project's environments on the server, one
// per line, as addresses: <environment>, or <instance>/<environment> for a
// project with instances (directories with releases).
func EnvironmentsScript(t *Target) string {
	glob := `"$dir"/*/releases`
	if t.Project.Instances {
		glob = `"$dir"/*/*/releases`
	}
	return "set -eu\n" + basePrelude(t, "--environments") + `dir="$root"/` + Quote(t.Project.Name) + `
for r in ` + glob + `; do
  [ -d "$r" ] || continue
  d=${r%/releases}
  # A --destroy cut off while it removed one (removeBase).
  case "${d##*/}" in *.rm.*) continue ;; esac
  printf '%s\n' "${d#"$dir"/}"
done
`
}

// InstanceExistsScript prints "yes" when the target's instance has a
// directory on the server, else "no": --release asks before creating a
// new one. An answer, never the exit code: a failure (an older server's
// devopsy refusing) must stop the release, not read as a new instance.
func InstanceExistsScript(t *Target) string {
	dir := t.Project.Name + "/" + t.Instance
	return "set -eu\n" + basePrelude(t, "") + `if [ -d "$root"/` + Quote(dir) + ` ]; then echo yes; else echo no; fi
`
}

// RoleHoldersScript prints the compose projects running a container with
// the role, one per line: --release checks it before uploading anything,
// in its first session, which checks the server first (basePrelude).
func RoleHoldersScript(t *Target, role string) string {
	return "set -eu\n" + basePrelude(t, "") + "docker ps --filter " + Quote("label=devopsy.role="+role) + ` --format '{{.Label "com.docker.compose.project"}}' | sort -u
`
}

// LeftoverScript lists, deepest first, the directories of t's levels (its
// instance's, then its project's) that hold nothing but their .env (and
// the lock --vars-project and --vars-instance take) once no environment
// is left in them, each after a tab "env", or "images" for one holding only
// the record of the images its removals left: what --destroy leaves, since the .env is shared by
// every environment of that level; one with neither is removed. With remove, it removes them instead,
// checking again under the same rules: --destroy --purge.
func LeftoverScript(t *Target, remove bool) string {
	// Listing, a level holding nothing to ask about (no .env, no record:
	// a lock alone) goes without a word (review: --destroy warned that
	// its .env stays, about none).
	act := `if [ -e "$d/.env" ]; then printf '%s\tenv\n' "$d"; elif [ -s "$d/` + ImagesLeftFile + `" ]; then printf '%s\timages\n' "$d"; else rm -f "$d/.lock" "$d/` + ImagesLeftFile + `" "$d/` + ImagesLeftFile + `.tmp" && rmdir "$d" 2>/dev/null || exit 0; fi`
	if remove {
		// What went is noted before it is said: a say that fails (the session gone) loses no note.
		note := func(kind string) string {
			return activityWrite + ` note ` + kind + ` --env "${d#"$root"/}/" --pid "$$" --changed "$lr" 4>&- </dev/null >/dev/null 2>&1 || true`
		}
		act = `lr=
[ ! -e "$d/.env" ] || lr=` + activity.LeftoverEnv + `
[ ! -s "$d/` + ImagesLeftFile + `" ] || lr="$lr ` + activity.LeftoverImages + `"
if [ -s "$d/` + ImagesLeftFile + `" ]; then
  devopsy --say info "forgot the images $d's removals left for a later pruning: $(cut -f 4 "$d/` + ImagesLeftFile + `" | paste -sd, - | sed 's/,/, /g')"
fi
rm -f "$d/.env" "$d/.lock" "$d/` + ImagesLeftFile + `" "$d/` + ImagesLeftFile + `.tmp"
# A level in a directory this user cannot change stays: a project user's tree, which root made
# in the deploy user's release root, is its admin's to remove.
if [ -w "${d%/*}" ]; then
  rmdir "$d" && { ` + note(activity.KindLeftoverRemoved) + `; } && devopsy --say info "removed $d"
else
  [ -z "$lr" ] || { ` + note(activity.KindLeftoverEmptied) + `; }
  devopsy --say info "emptied $d, which stays: the directory it is in is not this user's"
fi`
	}
	s := "set -eu\n" + basePrelude(t, activity.KindDestroy) + "child=.env\n"
	for i := len(t.Levels) - 1; i >= 0; i-- {
		s += `d="$root"/` + Quote(t.Levels[i].Dir) + `
[ -d "$d" ] || exit 0
[ -z "$(ls -A "$d" | grep -vxF -e .env -e .lock -e ` + ImagesLeftFile + ` -e ` + ImagesLeftFile + `.tmp -e "$child" || true)" ] || exit 0
` + act + `
child=${d##*/}
`
	}
	return s
}
