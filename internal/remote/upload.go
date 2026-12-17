package remote

import (
	"regexp"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
)

// A release's upload and its id.

// serverReady is what every release needs of the server (ServerReadyFlag), its release root
// among it, checked first in what may make $base (an upload, a first release's inherited
// variables): a refusal leaves nothing.
func serverReady(t *Target, words ...string) string {
	return devopsyCall("", append([]string{ServerReadyFlag, ServerRef(t)}, words...), false) + "\n"
}

// UploadScript extracts a release from stdin, under the release lock,
// and prints its id on stdout, its only output there: chosen by the
// server's devopsy (ReleaseIDFlag), never the operator's clock.
//
// A release of a marked environment that does not sync (syncs false) is
// refused here, under the lock, before LockedMarker: devopsy sends no tar
// and no release is left, with no session of its own to find the mark.
// One that syncs goes on: the sync is the fix (partialGuard refuses the
// rest at activation). asked is the job's kind (basePrelude), a release's whether it syncs or
// not.
func UploadScript(t *Target, asked string, syncs bool) string {
	guard := ""
	if !syncs {
		guard = `if [ -e "$base/` + SyncStartedFile + `" ] || [ -e "$base/` + SyncTakenFile + `" ]; then
  devopsy --say error "@` + TypedAddress(t) + `'s data is from a sync that did not complete, and nothing runs on it until one does: nothing released" ` + syncFixes(t) + `
  exit 1
fi
` + markRefusal(t, "nothing released", syncFixes(t, ReleaseSyncFix(HintAddress(t))), "", "exit 1")
	}
	return "set -eu\n" + basePrelude(t, asked) + serverReady(t) + releasePrelude(t, true) + guard + lockedGate(false, "") + `id=$(devopsy ` + ReleaseIDFlag + ` "$base/releases")
rel="$base/releases/$id"
[ ! -e "$rel" ] || { devopsy --say error "release $id exists already on $base"; exit 1; }
rm -rf "$rel.tmp"
mkdir -p "$rel.tmp"
# The failed mark's spare (markFailed), made while the upload has room.
: >"$rel.tmp/` + FailedSpareFile + `"
# -m: extraction time, not archive times (clock skew warnings; builds use
# content, not times). Guarded: a session gone silently would leave tar
# waiting, the release lock held, until TCP gives up. A failure takes the
# .tmp along: nothing of a cut upload stays.
if ! devopsy ` + StdinGuardFlag + ` | tar -xzmf - -C "$rel.tmp"; then
  rm -rf "$rel.tmp"
  exit 1
fi
# Pending until its activation switches to it: one that never gets there
# (cut, interrupted, its session gone) is never rolled back to nor kept.
: >"$rel.tmp/` + PendingFile + `"
mv "$rel.tmp" "$rel"
# The upload's note in the activity log: where the release came from (its record).
` + activityWrite + ` note ` + activity.KindUpload + ` --env ` + Quote(t.Path) + ` --pid "$$" --release-dir "$rel" </dev/null >/dev/null 2>&1 || true
echo "$id"
`
}

// ReleaseIDFlag is the hidden devopsy flag that prints a new release's
// id (NextReleaseID) for the releases in a directory.
const ReleaseIDFlag = "--release-id"

// ReleaseIDFormat is a release id: a UTC second, 20261019214911.
var ReleaseIDFormat = regexp.MustCompile(`^[0-9]{14}$`)

const releaseIDLayout = "20060102150405"

// NextReleaseID is a new release's id: now's second, or a second past the
// newest of ids when that is not earlier. Why: ids order releases (pruning,
// rollbacks, --releases), so a release is always newer than every one
// there, whether two land in one second or older ids came from another
// clock (an operator's, before the server chose them).
func NextReleaseID(now time.Time, ids []string) string {
	next := now.UTC().Truncate(time.Second)
	for _, id := range ids {
		if !ReleaseIDFormat.MatchString(id) {
			continue
		}
		if t, err := time.Parse(releaseIDLayout, id); err == nil && !t.Before(next) {
			next = t.Add(time.Second)
		}
	}
	return next.Format(releaseIDLayout)
}
