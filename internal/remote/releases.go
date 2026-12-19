package remote

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/images"
	"github.com/hanoii/devopsy-cli/internal/layout"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// --releases: the script listing an environment's releases, their parse and their grid, and
// a removal of some.

// ReleasesScript prints one line per release, newest first: id, current
// or -, its state (- , failed, rolled-back, incomplete, in-progress,
// syncing or cut), its images (ImagesFile's names, each with =version or
// a short digest, space separated) and the record JSON, tab separated.
// First, the project's ImagesLeftFile, each line after left.
func ReleasesScript(t *Target) string {
	return "set -eu\n" + basePrelude(t, "--releases") + fmt.Sprintf(`if `+plainDir+`; then
  devopsy --say error "$base is a plain devopsy directory, without releases"
  exit 1
fi
left=`+leftPath(t)+`
# awk ends every line: a last one cut short of its newline would take
# the first release's.
[ ! -s "$left" ] || awk -v t="$(printf '\t')" '{ print "left" t $0 }' "$left"
[ -d "$base/releases" ] || exit 0
cur=$(readlink "$base/current" 2>/dev/null || true)
syncing=; if `+SyncRunning+`; then syncing=1; fi
# An activation cut off past its switch (ActivatingFile, nothing holding
# the lock): the release it made current.
cut_id=; if read_activating && ! `+LockBusy+`; then cut_id=$ra_id; fi
`+releasesListed+` | while read -r r; do
  c=-; [ "releases/$r/`+CodeDir+`" = "$cur" ] && c=current
  # A pending release is under way while its activation holds its
  # marker's lock (asked without waiting), whatever else marks it (it
  # is fetching), else it was cut off before its switch.
  p="$base/releases/$r/`+PendingFile+`"
  f=-
  # Through a redirection: flock's own open of a path creates the file,
  # which could bring the marker back on a release going live meanwhile.
  if [ -e "$p" ] && ! { flock -n -s 7; } 2>/dev/null 7<"$p" && [ -e "$p" ]; then
    f=in-progress
  else
    [ ! -e "$p" ] || f=incomplete
    # A release cut off mid-fetch is failed too, recovered or not.
    { [ -e "$base/releases/$r/`+FailedFile+`" ] || [ -e "$base/releases/$r/`+FetchingFile+`" ]; } && f=failed
    [ ! -e "$base/releases/$r/`+RolledBackFile+`" ] || f=rolled-back
    # The current release, while a sync into it runs.
    [ "$c" != current ] || [ -z "$syncing" ] || [ "$f" != - ] || f=syncing
    [ "$c" != current ] || [ "$r" != "$cut_id" ] || [ "$f" != - ] || f=cut
  fi
  # Names, each with its version or short digest (name=version): the
  # ids stay on the server.
  i=
  [ ! -f "$base/releases/$r/%s" ] || i=$(awk -F '\t' '$1 != "" { v = $6; if (v == "" && $5 != "") { v = $5; sub(/.*@/, "", v); v = substr(v, 1, 19) } n = $1 (v == "" ? "" : "=" v); if (!seen[n]++) printf "%%s ", n }' "$base/releases/$r/%s")
  printf '%%s\t%%s\t%%s\t%%s\t' "$r" "$c" "$f" "$i"
  [ ! -f "$base/releases/$r/%s" ] || tr -d '\n' < "$base/releases/$r/%s"
  echo
done
`, ImagesFile, ImagesFile, RecordFile, RecordFile)
}

// Release is one line of ReleasesScript's output.
type Release struct {
	ID              string
	Current, Failed bool
	// RolledBack: a rollback left it (images.RolledBackFile).
	RolledBack bool
	// Incomplete: uploaded, never made current, nothing running it now
	// (PendingFile); InProgress: the same while a release runs.
	Incomplete, InProgress bool
	// Syncing: current, while a sync's holder copies into it, from before its prepare to after its
	// finish, never through its run step (SyncRunning).
	Syncing bool
	// Cut: current, made so by an activation cut off past its switch
	// (ActivatingFile).
	Cut bool
	// Images are the names it runs (ImagesFile), each followed by = and
	// its version or short digest when the listing has one: what a
	// rollback to it restores, and what removing it may free.
	Images []string
	Record Record
}

// ParseReleases reads ReleasesScript's output, newest first.
func ParseReleases(out string) []Release {
	var rs []Release
	for _, line := range strings.Split(out, "\n") {
		parts := strings.SplitN(strings.TrimRight(line, "\r"), "\t", 5)
		if len(parts) < 3 || parts[0] == "left" {
			continue
		}
		r := Release{ID: parts[0], Current: parts[1] == "current", Failed: parts[2] == "failed", RolledBack: parts[2] == "rolled-back",
			Incomplete: parts[2] == "incomplete", InProgress: parts[2] == "in-progress", Syncing: parts[2] == "syncing", Cut: parts[2] == "cut"}
		if len(parts) > 3 {
			r.Images = strings.Fields(parts[3])
		}
		if len(parts) == 5 {
			_ = json.Unmarshal([]byte(parts[4]), &r.Record)
		}
		rs = append(rs, r)
	}
	return rs
}

// State is the release's state as --releases shows it, in capitals
// (FAILED, ROLLED BACK, INCOMPLETE, IN PROGRESS, SYNCING, CUT), empty for
// one that is fine.
func (r Release) State() string {
	switch {
	case r.Failed:
		return "FAILED"
	case r.RolledBack:
		return "ROLLED BACK"
	case r.Incomplete:
		return "INCOMPLETE"
	case r.InProgress:
		return "IN PROGRESS"
	case r.Syncing:
		return "SYNCING"
	case r.Cut:
		return "CUT"
	}
	return ""
}

// cells are the release as --releases lists it, quoted as they show
// (report.Copyable): * for the current one and its id, who, mode,
// its commit (Record.CommitWords), a restore's snapshot, and its state.
func (r Release) cells() []string {
	mark := " "
	if r.Current {
		mark = "*"
	}
	src := r.Record.Mode
	if r.Record.Commit != "" {
		src += " " + r.Record.CommitWords()
		if r.Record.Dirty {
			src += "+dirty"
		}
	}
	if r.Record.Restore != "" {
		src += ", restore of snapshot " + r.Record.Restore
	}
	return []string{report.Copyable(mark + " " + r.ID), report.Copyable(r.Record.By), report.Copyable(src), r.State()}
}

// ReleasesGrid lays out rs as --releases lists them, in columns, each
// release's images on the line under it when images is set, in a box with
// borders.
func ReleasesGrid(rs []Release, images, borders bool) *layout.Grid {
	g := &layout.Grid{}
	if borders {
		g.Border = layout.Box
	}
	// Each release's images on the line under it, with borders as
	// without: a row across a box, which widens no column for the others.
	for _, r := range rs {
		g.Rows = append(g.Rows, layout.Row{Cells: layout.Cells(r.cells()...)})
		if !images || len(r.Images) == 0 {
			continue
		}
		shown := make([]string, len(r.Images))
		for i, img := range r.Images {
			// name=version: the version or short digest the release ran.
			if ref, v, ok := strings.Cut(img, "="); ok {
				img = ref + " (" + v + ")"
			}
			shown[i] = report.Copyable(img)
		}
		g.Rows = append(g.Rows, layout.Row{Indent: 4, Cells: []layout.Cell{{Text: strings.Join(shown, " "), Span: true}}})
	}
	return g
}

// Left is an image a removal could not remove, from ImagesLeftFile.
type Left struct {
	Time            time.Time
	Name, Release   string // the compose name and release that listed it
	Ref, Image, Why string
}

// ParseLeft reads ReleasesScript's left lines.
func ParseLeft(out string) []Left {
	var ls []Left
	for _, line := range strings.Split(out, "\n") {
		parts := strings.SplitN(strings.TrimRight(line, "\r"), "\t", 7)
		if len(parts) != 7 || parts[0] != "left" {
			continue
		}
		sec, _ := strconv.ParseInt(parts[1], 10, 64)
		ls = append(ls, Left{Time: time.Unix(sec, 0).UTC(), Name: parts[2], Release: parts[3], Ref: parts[4], Image: parts[5], Why: parts[6]})
	}
	return ls
}

// FormatReleases turns ReleasesScript output into a table (in a box with
// borders, widening up to wide, the terminal's width, 0 for none), each
// release's images on the line under it, then the project's images left
// behind.
func FormatReleases(out string, borders bool, wide int) string {
	var b strings.Builder
	g := ReleasesGrid(ParseReleases(out), true, borders)
	g.MaxWidth = wide
	b.WriteString(g.String())
	if b.Len() == 0 {
		b.WriteString("No releases yet.\n")
	}
	// A name kept while a release's tool runs by it is no failure: under a heading of its own.
	var left, kept []Left
	for _, l := range ParseLeft(out) {
		if l.Why == images.ToolKeeps {
			kept = append(kept, l)
		} else {
			left = append(left, l)
		}
	}
	for _, g := range []struct {
		head string
		ls   []Left
	}{
		{"Images the project's removals left (each pruning retries):", left},
		{"Images kept after their release went, for the tools still running on them (each pruning removes one once no tool runs on it):", kept},
	} {
		if len(g.ls) == 0 {
			continue
		}
		b.WriteString("\n" + g.head + "\n")
		// Each name and what it is of in columns, why under it, quoted as
		// they show: the server's file holds them.
		names := &layout.Grid{}
		for _, l := range g.ls {
			names.Rows = append(names.Rows, layout.Row{Indent: 2, Cells: layout.Cells(report.Copyable(l.Ref),
				report.Copyable(l.Name)+", release "+report.Copyable(l.Release)+", "+l.Time.Format("2006-01-02 15:04"))})
			if l.Why != images.ToolKeeps {
				names.Rows = append(names.Rows, layout.Row{Indent: 4, Cells: []layout.Cell{{Text: report.Copyable(l.Why), Span: true}}})
			}
		}
		b.WriteString(names.String())
	}
	return b.String()
}

// ReleasesRemoveScript removes releases by id, under the release lock and
// the server's image lock (exclusive, waiting up to 10 minutes): a
// fetch cut off is recovered first (img recover), then every id is
// checked again, refusing them all when one is gone or current, then each
// release's images (img remove) and directory go, and img prune
// runs once.
//
// goneOK (the ids came from failed) passes over a release a pruning took
// meanwhile.
//
// Its operation (releases-remove) starts once it holds the release lock,
// the ids asked its start's, the ids removed its record's as each goes
// (--images remove-releases, by StopperEnv): a refusal of the ids is
// refused, a wait for the image lock given up busy, the gate's session
// gone cancelled, any other failure failed in its images step.
func ReleasesRemoveScript(t *Target, projectName string, ids []string, goneOK bool) string {
	flag := ""
	if goneOK {
		flag = "--gone-ok "
	}
	return "set -eu\n" + basePrelude(t, activity.KindReleasesRemove) + `if [ ! -d "$base/releases" ]; then
  devopsy --say error "$base has no releases"
  exit 1
fi
` + NoExit255 + releaseLock(false, false) + activityHelpers(activity.KindReleasesRemove, t.Path) + `act_start --changed ` + Quote(strings.Join(ids, " ")) + `
` + untilAckGate + releaseImages(projectName, t) + `prev=$(readlink "$base/current" 2>/dev/null || true)
prev=${prev%/` + CodeDir + `}
act_ph=images
image_lock exclusive removing || { il_rc=$?; ` + saidOutcome("nothing removed") + `; exit "$il_rc"; }
` + lockedGate(true, "image_unlock; act_result cancelled; ") + `img recover "$base"
# Every id checked first (gone, current: nothing removed, refused), then
# each with its images (images.RemoveReleases).
img_checked remove-releases ` + flag + `"$base" ` + quoteAll(ids) + ` || { rr=$?; image_unlock; ` + actChecked("$rr") + `; }
img prune
image_unlock
`
}
