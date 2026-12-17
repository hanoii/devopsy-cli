package remote

import (
	"fmt"
	"strings"

	"github.com/hanoii/devopsy-cli/internal/report"
)

// StatusFactsFlag is the hidden flag behind @<target> --status: run by
// its session on the server, in the environment's current release (or a
// plain devopsy directory), it prints that environment's facts as one
// JSON document (StatusFacts), which the operator's devopsy formats and
// judges. With StatusNoProject, the server's disks alone: an environment
// with no release live.
const (
	StatusFactsFlag = "--status-facts"
	StatusNoProject = "--no-project"
)

// StatusFacts are what --status shows of an environment's project and
// its server: facts, judged by the operator, but for Entries, which are
// said where they are found (the images' lines, the status capability's).
type StatusFacts struct {
	// Project is the compose project's name.
	Project    string            `json:"project,omitempty"`
	Containers []StatusContainer `json:"containers"`
	// Entries are the lines on its images (in a release) and the status
	// capability's, in order.
	Entries []StatusEntry `json:"entries,omitempty"`
	// Disks are the server's (on a server only); SnapshotRoot, its
	// snapshot root, tells their fixes.
	Disks        []Disk `json:"disks,omitempty"`
	SnapshotRoot string `json:"snapshot_root,omitempty"`
}

// StatusContainer is a container as docker compose ps lists it, or a
// service of the compose file with none (State StatusNoContainer).
type StatusContainer struct {
	Service  string `json:"service"`
	State    string `json:"state"`
	Health   string `json:"health,omitempty"`
	Status   string `json:"status,omitempty"`
	ExitCode int    `json:"exit_code"`
	// Level is the operator's: StatusWarning when it needs attention.
	Level string `json:"level,omitempty"`
}

// StatusNoContainer is the state of a service with no container.
const StatusNoContainer = "none"

// StatusEntry is a fact --status shows under its key: one or more lines
// at a level (StatusInfo, StatusHighlight, StatusWarning), with the
// ways to act on it. Section and Group place it in a report laid out in
// parts (--server-info's server, projects, leftovers; a project in
// projects), empty in a flat one; Instance places it under its group's
// instance (an environment's row, a claim's, what is left of one), shown
// under the instance's name; Parent nests a row under the row of that name in its group and
// instance (a child environment under its parent), a level deeper; Head marks a line of its group's heading,
// or of its instance's with Instance, shown on the name's line; Name is what a row is of when
// its key does not say it (a gone environment's long name, keyed gone),
// a row of its own apart from another of the same key; Cells are its first line's
// cells, a row aligned with the others of its run, Lines[0] holding them
// joined.
type StatusEntry struct {
	Level    string          `json:"level"`
	Section  string          `json:"section,omitempty"`
	Group    string          `json:"group,omitempty"`
	Instance string          `json:"instance,omitempty"`
	Parent   string          `json:"parent,omitempty"`
	Head     bool            `json:"head,omitempty"`
	Key      string          `json:"key"`
	Name     string          `json:"name,omitempty"`
	Lines    []string        `json:"lines"`
	Cells    []string        `json:"cells,omitempty"`
	Remedies []report.Remedy `json:"remedies,omitempty"`
}

// CellsJoined is cells as an entry's line: two spaces between those
// not empty (an empty one only keeps the next aligned).
func CellsJoined(cells ...string) string {
	var said []string
	for _, c := range cells {
		if c != "" {
			said = append(said, c)
		}
	}
	return strings.Join(said, "  ")
}

// An entry's levels: a highlight is a fact shown in bold, one people
// look for (a project's URL); a warning needs attention, and --status
// then exits 3.
const (
	StatusInfo      = "info"
	StatusHighlight = "highlight"
	StatusWarning   = "warning"
)

// StatusScript prints what the server knows about a target, for --status:
// "plain" for a plain devopsy directory, "none" for an unreleased one
// (with the newest release's id when it failed),
// else tab-separated header lines (release <id> <record JSON>, kept <n>,
// synced <time or empty>, partial <the mark> when a sync or an import
// left its data partial, left <services> that an operation cut off left
// stopped), then "---" and the facts (StatusFactsFlag): the current
// release's, else the server's disks alone.
func StatusScript(t *Target) string {
	facts := devopsyCall("", []string{StatusFactsFlag}, true)
	return "set -eu\n" + basePrelude(t, "--status") + `if ` + plainDir + `; then
  echo plain
  echo ---
  cd "$base" && ` + facts + `
fi
` + EnvStatus + `
# As EnvStatus tells it: current a link to a release (a directory there
# is what Docker made of a failed release's bind mounts: "none").
cur=$(readlink "$base/current" 2>/dev/null || true)
echo ---
if [ -n "$cur" ] && [ -d "$base/$cur/.devopsy" ]; then
  cd "$base/current" && ` + facts + `
fi
` + devopsyCall("", []string{StatusFactsFlag, StatusNoProject}, true) + `
`
}

// EnvStatus prints an environment's state lines ($base set), which
// --status and --server-info read: "none" (with the newest release's id
// when it failed), else release, kept, synced (and synced-from, the last
// sync's parent and where it was), the current release's own
// address and its parent's (target, parent, from devopsy's own lines of its
// TargetEnvFile, above ImportedMarker) and
// cut; then
// partialStatus's, and "busy" while something holds its release lock (a
// mark is then what is running: a restore's, an import's, a sync's).
var EnvStatus = fmt.Sprintf(`cur=$(readlink "$base/current" 2>/dev/null || true)
if [ -z "$cur" ] || [ ! -d "$base/$cur/.devopsy" ]; then
`+strings.ReplaceAll(noneStatus, "%", "%%")+`else
  cur=${cur%%/`+CodeDir+`}
  printf 'release\t%%s\t' "${cur#releases/}"
  tr -d '\n' < "$base/$cur/%s" 2>/dev/null || true
  echo
  kept=0; for r in "$base"/releases/*; do [ ! -d "$r" ] || { case "$r" in *.tmp) continue ;; esac; [ -e "$r/`+FailedFile+`" ] || [ -e "$r/`+FetchingFile+`" ] || [ -e "$r/`+PendingFile+`" ] || [ -e "$r/`+RolledBackFile+`" ] || kept=$((kept + 1)); }; done
  printf 'kept\t%%s\n' "$kept"
  # The last sync that completed, whatever its run step did after it.
  printf 'synced\t%%s\n' "$(cut -f1 "$base/`+SyncedFile+`" 2>/dev/null)"
  # Its parent then, and whether it was on this server.
  if [ -s "$base/`+SyncedFile+`" ]; then printf 'synced-from\t%%s\n' "$(cut -f2,3 "$base/`+SyncedFile+`")"; fi
`+strings.ReplaceAll(SyncedID, "%", "%%")+`
  # Where the release went and its parent, as its release resolved both:
  # --server-info nests a child under the environment its parent is here.
  # Devopsy's own lines, above the imports (ImportedMarker), as PlaceIn reads them: a line
  # an import brought under one of these names is none of them.
  sed -n "/`+strings.ReplaceAll(sedLiteral(ImportedMarker), "%", "%%")+`/q; s/^DEVOPSY_TARGET='\(.*\)'\$/target`+"\t"+`\1/p; s/^DEVOPSY_PARENT_TARGET='\(.*\)'\$/parent`+"\t"+`\1/p" "$base/$cur/`+TargetEnvFile+`" 2>/dev/null || true
fi
`+partialStatus+`
if `+LockBusy+`; then echo busy; fi
`, RecordFile)

// sedLiteral is text as a basic regular expression matching it alone, for a sed address or
// pattern between slashes inside a script's double quotes: text holds none of the shell's own
// (a quote, a $, a backquote) nor a newline.
func sedLiteral(text string) string {
	var b strings.Builder
	for _, r := range text {
		if strings.ContainsRune(`\/.*[]^$`, r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// SyncedID prints the id of the last sync that completed (SyncedFile's fourth field) as
// "synced-id", for EnvStatus and SweepState alike: the sweep tells a holder cut past its copy by
// it, --status reads nothing of it.
const SyncedID = `if [ -s "$base/` + SyncedFile + `" ]; then printf 'synced-id\t%s\n' "$(cut -f4 "$base/` + SyncedFile + `")"; fi
`

// noneStatus prints the line of an environment with nothing current: "none", with the newest
// release's id when it failed (a first one that did not go live, or was taken down).
var noneStatus = `  r=$(` + newestRelease + `) || true
  if [ -n "$r" ] && [ -e "$base/releases/$r/` + FailedFile + `" ]; then
    printf 'none\t%s\n' "$r"
  else
    echo none
  fi
`

// partialStatus prints StatusScript's sync lines: "syncing" while a
// sync into the environment holds its sync lock, "importing" while an import does,
// "snapshot" while a snapshot is taken, else "source" while a sync from
// it (or an export) holds its sync lock, "wiping" for a reset cut in its wipe, then
// CutLines' lines while nothing holds the release lock. A sync is checked first: a
// --release-sync of an import-marked child reads "syncing". Inside EnvStatus's format.
var partialStatus = strings.ReplaceAll(`if `+SyncRunning+`; then
  echo syncing
elif `+ImportRunning+`; then
  echo importing
fi
if `+SnapshotRunning+`; then
  echo snapshot
elif `+SourceBusy+`; then
  echo source
fi
if `+WipingCut+`; then echo wiping; fi
`+CutLines(LockBusy, SourceBusy), "%", "%%")

// CutLines prints what an operation cut off left in $base, the lines --status reads of it
// (parseStatus) and the activity's sweep words a cut from (SweepState): "cut" with the activating
// mark (ActivatingFile) once its release is current (one cut before its switch is still pending,
// as --releases' CUT says); "partial" with the mark (SyncIncompleteFile), or empty for a sync's
// files no holder settled. Then, mark or not, what one killed outright left stopped (unmarked,
// the next lock-taker starts it, settleStops; under a mark, the mark keeps it down), by who
// stopped it: "left" with the record's stop lines (a sync's own among them), "left-by" with a
// stopper (a stop line's third field, an operation's record id) and the services it stopped,
// "left-make" with its
// make lines (what a finish could not make), "left-snapshot" with a take's id and its services;
// "files" with the id of the sync whose files no holder settled, and "left-own" with a sync's id
// and the services it stopped itself: the sweep tells a holder's own by them, and --status reads
// the mark before any of them. All but the mark
// only where busy, the shell's test of the release lock held by another, fails, the left lines
// also only where source, its test of a sync from the environment running (SourceBusy), fails.
func CutLines(busy, source string) string {
	return `cl_cur=$(readlink "$base/current" 2>/dev/null || true)
cl_cur=${cl_cur%/` + CodeDir + `}
if [ -e "$base/` + ActivatingFile + `" ] && ! ` + busy + ` && [ "$(cut -f1 "$base/` + ActivatingFile + `")" = "${cl_cur#releases/}" ]; then printf 'cut\t%s\n' "$(cat "$base/` + ActivatingFile + `")"; fi
cl_files=
{ [ -e "$base/` + SyncStartedFile + `" ] || [ -e "$base/` + SyncTakenFile + `" ]; } && ! ` + busy + ` && cl_files=1
cl_left=
[ -s "$base/` + SyncStateFile + `" ] && ! ` + busy + ` && ! ` + source + ` && cl_left=1
if [ -e "$base/` + SyncIncompleteFile + `" ]; then
  printf 'partial\t%s\n' "$(cat "$base/` + SyncIncompleteFile + `" 2>/dev/null)"
elif [ -n "$cl_files" ]; then
  printf 'partial\t\n'
fi
if [ -n "$cl_left" ]; then
  awk '$1 == "stop" && NF == 3 && index(" " s, " " $2 " ") == 0 { s = s $2 " "; b[$3] = b[$3] $2 " " }
    $1 == "make" && NF == 2 && index(" " m, " " $2 " ") == 0 { m = m $2 " " }
    $1 == "snapshot" && NF == 3 { n[$2] = n[$2] $3 " " }
    END { if (s != "") printf "left\t%s\n", s; for (i in b) printf "left-by\t%s\t%s\n", i, b[i]; if (m != "") printf "left-make\t%s\n", m; for (i in n) printf "left-snapshot\t%s\t%s\n", i, n[i] }' "$base/` + SyncStateFile + `"
fi
if [ -n "$cl_files" ]; then
  cat "$base/` + SyncStartedFile + `" "$base/` + SyncTakenFile + `" 2>/dev/null | awk 'NR == 1 && NF == 2 { printf "files\t%s\n", $2 } { exit }'
fi
if [ -n "$cl_left" ]; then
  awk '$1 == "own" && NF == 3 { o[$2] = o[$2] $3 " " } END { for (i in o) printf "left-own\t%s\t%s\n", i, o[i] }' "$base/` + SyncStateFile + `"
fi
`
}
