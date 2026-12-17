package remote

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/images"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// The server's image lock in a script, and a release's fetch under it.

// ImagesLock is a server user's image lock, in the directory its
// --release-settings names (images=, $images_dir in a script): the deploy
// user's release root, a project user's home. Shared while a release
// fetches and bookmarks its images or restores them, exclusive while one
// removes them (releaseImages). Images are the server's, shared by every
// project on it; a project user's are kept from the deploy user's
// removals by its claims' holds.
const ImagesLock = ".devopsy-images.lock"

// ImagesHolders is the directory where each holder of ImagesLock writes a
// file named after its shell's pid (start time, compose name, what it
// does), so whoever waits can say who holds it and for how long.
const ImagesHolders = ".devopsy-images.holders"

// HolderLine is a holder's file in ImagesHolders as image_lock writes its
// own and image_holders reads it: the time it took the lock, who (spaces as
// _) and what it does, for a holder in Go (the door's claim).
func HolderLine(at time.Time, who, doing string) string {
	return fmt.Sprintf("%d %s %s\n", at.Unix(), strings.ReplaceAll(who, " ", "_"), doing)
}

// ImagesLeftFile, in a project's directory, records the names Docker
// refused to remove (images.LeftFile): --releases lists them, and the
// project's removals retry them.
const ImagesLeftFile = images.LeftFile

// leftPath is ImagesLeftFile's path in a script, in t's project's directory
// under the release root: what --releases lists. The server's devopsy
// finds it the same way for everything that writes it (cmd/devopsy's
// serverImages), told nothing by the scripts.
func leftPath(t *Target) string {
	return `"$root"/` + Quote(strings.SplitN(t.Path, "/", 2)[0]) + `/` + ImagesLeftFile
}

// releaseImages defines the shell functions that give each release its own
// images. The rules are the server's devopsy's (--images,
// internal/images: bookmarks, restores, removals, the record), and so
// are the settings: the server's image lock and the project's record
// from its release root, the mode of each release from that release's
// own record (images.ModeOf); the script passes only the environment's
// name and the address for hints (an older server, which took them from
// the script, refuses: RecordModeFeature). The script keeps what needs
// the shell: the lock, which a fetch's children inherit, and fetching on
// a terminal.
//
//   - img <action> ...: devopsy --images for the environment (its compose
//     name).
//   - fetch_images <dir>: builds or pulls a release's images, by the
//     release's own mode (fetchImages).
//   - image_lock shared|exclusive <doing> [now] and image_unlock: the
//     server's image lock (ImagesLock) on fd 8, always taken after the
//     release lock (fd 9). With now it never waits; otherwise up to 10
//     minutes, naming the holders (image_holders). Returns LockGaveUpExit when it
//     could not take it in time (now: at once), its wait given up a lock-gave-up note
//     first (act_gave_up), 130 when a signal ended its wait,
//     and 1 when Docker does not answer a removal's take (removals need it, or
//     every image would look gone), $il_busy saying why. A flock ends with its
//     processes, so a holder that dies frees it; a fetch's children keep
//     it until they end, as they keep the release lock.
func releaseImages(projectName string, t *Target) string {
	fetch := fetchImages(projectName)
	name := t.ComposeName()
	if name == "" {
		name = projectName
	}
	holder := name
	if holder == "" {
		holder = "a release"
	}
	// img_checked is img for a check whose refusal's code the script reads (CheckCodesEnv: check,
	// restore and rollback-target in the fetch's chain and a rollback's start).
	imgArgs := []string{"--images", "--name", name, "--address", HintAddress(t)}
	accept := ` ${` + ImagesAcceptEnv + `:+--accept "$` + ImagesAcceptEnv + `"} "$@"; }`
	return fetch + `il_busy=
img() { ` + devopsyCall(projectName, imgArgs, false) + accept + `
img_checked() { ` + checkCall(projectName, imgArgs) + accept + `
image_holders() {
  ih=
  ih_now=$(date +%s)
  for ih_f in "$images_dir/` + ImagesHolders + `"/*; do
    [ -f "$ih_f" ] || continue
    if ! kill -0 "${ih_f##*/}" 2>/dev/null; then
      rm -f "$ih_f"
      continue
    fi
    read -r ih_since ih_who ih_what <"$ih_f" || continue
    ih_s=$((ih_now - ih_since))
    if [ "$ih_s" -ge 60 ]; then ih_t="$((ih_s / 60))m$((ih_s % 60))s"; else ih_t="${ih_s}s"; fi
    ih="${ih:+$ih, }$ih_who ($ih_what, $ih_t)"
  done
  echo "${ih:-another release}"
}
image_lock() {
  il_opt=
  [ "$1" = shared ] && il_opt=-s
  # This user's alone, one made open before closed: flock takes a read-only descriptor, and
  # another user's exclusive holder would hold every removal on the server. A chmod that
  # fails goes on, as imagesLockAt does: the open is what holds the lock.
  (umask 077 && : >>"$images_dir/` + ImagesLock + `" && chmod 600 "$images_dir/` + ImagesLock + `") 2>/dev/null || :
  exec 8>"$images_dir/` + ImagesLock + `"
  if ! ` + lockNow(8, "$il_opt ") + `; then
    if [ "${3:-}" = now ]; then
      il_busy="the server's images are in use by $(image_holders)"
      exec 8>&-
      return ` + strconv.Itoa(LockGaveUpExit) + `
    fi
    ` + timerStart("il_t") + `    devopsy --say info "waiting for the server's images, held by $(image_holders), up to 10 minutes"
    il_s=0
    flock -w 600 $il_opt 8 || il_s=$?
    if [ "$il_s" -ne 0 ]; then
      il_held=$(image_holders)
      il_busy="the server's images are still held by $il_held"
      exec 8>&-
      # Above 128, a signal ended the wait (Ctrl-C), not the 10 minutes: an interrupt, no note.
      [ "$il_s" -le 128 ] || return 130
      act_gave_up ` + activity.LockImages + ` "$il_held"
      devopsy --say error "$il_busy after 10 minutes"
      return ` + strconv.Itoa(LockGaveUpExit) + `
    fi
    ` + sayTook("il_t", `"done waiting for the server's images"`) + `  fi
  # A project user's docker is the door's client, this devopsy (the same file, links resolved),
  # given the session's token: what it said passes on as it came, answered or not, and is the
  # door's refusal only when the door proved an error line of it (a frame of the session's token,
  # an own line or a long one's first part, its text an error's: report.Held's provedError).
  # Docker itself gets none, and its words, a warning the door proved, or anything the door passed
  # on unproven, are Docker not answering when it failed.
  il_door=
  [ "$1" != exclusive ] || il_door=$(unset -f devopsy; d=$(command -v docker) && v=$(command -v devopsy) && [ "$(readlink -f "$d")" = "$(readlink -f "$v")" ] && echo y) || il_door=
  il_said= il_v=0
  if [ "$1" = exclusive ]; then
    if [ -n "$il_door" ]; then il_said=$(` + proofAssign + `docker version 2>&1 >/dev/null) || il_v=$?; else il_said=$(docker version 2>&1 >/dev/null) || il_v=$?; fi
    [ -z "$il_said" ] || printf '%s\n' "$il_said" >&2
  fi
  if [ "$il_v" -ne 0 ]; then
    il_busy="Docker is not answering"
    if [ -n "$il_door" ] && [ -n "${dv_proof:-}" ]; then
      case $il_said in *"$(printf '\036')$dv_proof"[:+]` + Quote(report.Head(report.ErrorLevel)) + `*) il_busy="the door refused" ;; esac
    fi
    [ "$il_busy" != "Docker is not answering" ] || [ "${3:-}" = now ] || devopsy --say error "$il_busy"
    exec 8>&-
    # No wait gave up: a failure, as imagesLock.take's.
    return 1
  fi
  # Only for messages: a full disk must not fail the lock.
  mkdir -p -m 700 "$images_dir/` + ImagesHolders + `" 2>/dev/null && chmod 700 "$images_dir/` + ImagesHolders + `" 2>/dev/null || true
  (umask 077 && printf '%s %s %s\n' "$(date +%s)" ` + Quote(strings.ReplaceAll(holder, " ", "_")) + ` "$2" >"$images_dir/` + ImagesHolders + `/$$") 2>/dev/null || true
}
image_unlock() {
  rm -f "$images_dir/` + ImagesHolders + `/$$" 2>/dev/null || true
  exec 8>&-
}
`
}

// fetchImages defines fetch_images <dir>, which gets a release's images
// before it goes live, by the release's own mode (img mode: its record's,
// so a rollback's or a restart's fetch of a release made in another mode
// than the checkout's does what that release's did): build pulls the
// services without a build and builds the others, refreshing their base
// images; image pulls every service with an image, buildable ones
// included, so a tag missing from the registry fails there. Through
// `devopsy --`, past project commands named pull or build. Pulls are
// --quiet: without a terminal compose writes a line for each layer's
// every message.
//
// Either way every profile's services without a build are pulled too
// (ProfilePull): a tool run now and then (`--profile tools run --rm jq`)
// would otherwise keep the tag it pulled first, never its fixes. Pulled
// only: the listing stays the default services' (`config --images`), each
// tool bookmarked beside it (images.ToolsFile) and never pinned, and a
// profile's buildable services are neither built nor
// pulled, so a tool nobody pushed never fails a release. In build mode
// that is the same one pull; image mode pulls its default services'
// third-party images twice (a manifest request each, nothing
// downloaded), since Compose cannot pull a profile's non-buildable
// services and the default buildable ones in one call.
func fetchImages(projectName string) string {
	pull := devopsyCall(projectName, append([]string{"--"}, ProfilePull...), false)
	build := pull + " && " + devopsyCall(projectName, []string{"--", "build", "--pull"}, false)
	image := devopsyCall(projectName, []string{"--", "pull", "--quiet"}, false) +
		" && " + devopsyCall(projectName, append([]string{"--"}, ProfilePull...), false)
	// Never with devopsy's own compose file: a rollback's or a restart's
	// fetch is of the project's images, never of the holds the release's
	// last activation wrote, which may name an image nothing runs any more
	// (the restore decides the holds after). Image mode with none
	// (images.NoReleaseComposeEnv); build mode with the fetch's own
	// (img fetch-file, images.FetchComposeEnv), so each build lands under a
	// name only this fetch writes, which its record or restore adopts.
	return `fetch_images() {
  fi_mode=$(img mode "$1") || return
  ` + timerStart("fi_t") + `  if [ "$fi_mode" = ` + ModeImage + ` ]; then
    devopsy --say info "pulling images (image mode)"
    fi_cmd=` + Quote(image) + ` fi_env=` + images.NoReleaseComposeEnv + `
  else
    fi_builds=$(img fetch-file "$1") || return
    if [ "$fi_builds" = ` + images.FetchBuilds + ` ]; then
      devopsy --say info "pulling and building images (build mode)"
      fi_cmd=` + Quote(build) + `
    else
      # Nothing to build: compose's build would only warn that it has no service to build.
      devopsy --say info "pulling images (build mode, nothing to build)"
      fi_cmd=` + Quote(pull) + `
    fi
    fi_env=` + images.FetchComposeEnv + `
  fi
  # Compose's failure says only compose's lines: fi_failed tells the caller to say the
  # error (not on a signal, which says its own).
  (cd "$1/` + CodeDir + `" && export "$fi_env=1" && eval "$fi_cmd") || { fi_s=$?; [ -n "${fetch_sig:-}" ] || fi_failed=1; return "$fi_s"; }
  ` + sayTook("fi_t", `"images fetched"`) + `}
`
}

// ProfilePull is compose's arguments to pull every service without a
// build, every profile's included (fetchImages).
var ProfilePull = []string{"--profile", "*", "pull", "--quiet", "--ignore-buildable"}
