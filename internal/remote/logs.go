package remote

import (
	"fmt"
	"slices"
	"strings"
)

// A release's logs on the server: the session's saved, both read back for --log.

// LogSaveScript saves stdin as release id's log, or appends it (a
// rollback's). Nothing when the release is gone (a first release that did
// not go live).
func LogSaveScript(t *Target, id string, appendTo bool) string {
	redirect := ">"
	if appendTo {
		redirect = ">>"
	}
	return "set -eu\n" + basePrelude(t, "") + fmt.Sprintf(`d="$base/releases/"%s
[ -d "$d" ] || { cat > /dev/null; exit 0; }
umask 077
cat %s "$d/%s"
`, Quote(id), redirect, LogFile)
}

// LogReadScript prints the logs of the release whose id starts with
// prefix (the newest such), or, without one, of the one most recently
// written, for the operator to join (joinLogs): the server's log
// (ServerLogFile), the snapshot's (SnapshotLogFile), their tokens
// (ProofsFile) and the session's (LogFile), in that order (LogFiles),
// each after its size in bytes on a line of its
// own, then that many of its bytes, so a log written meanwhile never ends
// a part: a file not there an empty part, a read that fails an error
// naming its file, with the tool's own words, never an empty part. No
// copy: a server whose disk is full still shows its logs. A release whose
// logs are all empty or not there has no log (its server log and its
// snapshot log are made empty at its fetch's start, all a release cut in
// its fetch may have).
func LogReadScript(t *Target, prefix string) string {
	s := "set -eu\n" + basePrelude(t, "--log")
	// Some log of $d holds something, its tokens apart.
	var held []string
	for _, f := range LogFilesBut(ProofsFile) {
		held = append(held, `[ -s "$d/`+f+`" ]`)
	}
	logsHeld := strings.Join(held, " || ") + ";"
	if prefix == "" {
		// The snapshot log is no activation's: a release snapshot's tar that ends after a
		// rollback would otherwise make its release the one shown. An empty log is none, as
		// for --log <id>: a server log made before a switch never reached.
		var picked []string
		for _, f := range LogFilesBut(SnapshotLogFile, ProofsFile) {
			picked = append(picked, `"$base"/releases/*/`+f)
		}
		s += `f=$(ls -1t ` + strings.Join(picked, " ") + ` 2>/dev/null | while IFS= read -r lr_f; do if [ -s "$lr_f" ]; then printf '%s\n' "$lr_f"; break; fi; done) || true
[ -n "$f" ] || { devopsy --say error "no release logs in $base/releases yet"; exit 1; }
d=$(dirname "$f")
# A newer release under way (its pending file's lock held, asked without waiting, as
# --releases does) has no log before it ends: the one shown is an earlier release's.
n=$(` + newestRelease + `) || true
p="$base/releases/$n/` + PendingFile + `"
if [ -n "$n" ] && [ "$base/releases/$n" != "$d" ] && [ -e "$p" ] && ! { flock -n -s 7; } 2>/dev/null 7<"$p"; then
  devopsy --say info "release $n is under way: its log is saved once it ends, so this is an earlier release's"
fi
`
	} else {
		s += fmt.Sprintf(`r=$(`+releasesListed+` | grep -- "^"%s | head -n 1) || true
[ -n "$r" ] || { devopsy --say error "no release starting with "%s" in $base/releases" "its releases: $(`+releasesListed+` | tr '\n' ' ' | sed 's/ $//')"; exit 1; }
d="$base/releases/$r"
{ `+logsHeld+` } || { devopsy --say error "release $r has no log"; exit 1; }
`, Quote(prefix), Quote(prefix))
	}
	s += `devopsy --say info "the logs in $d"
for lr_f in ` + strings.Join(LogFiles, " ") + `; do
  [ -e "$d/$lr_f" ] || { echo 0; continue; }
  # BSD head takes no count of 0.
  lr_n=$(wc -c <"$d/$lr_f") && lr_n=$(printf '%s' "$lr_n" | tr -d ' ') && echo "$lr_n" && { [ "$lr_n" = 0 ] || head -c "$lr_n" "$d/$lr_f"; } ||
    { devopsy --say error "could not read $d/$lr_f"; exit 1; }
done
`
	return s
}

// A ReleaseLog is one of a release's log files, beside its code: every list of them, and each
// fact of one (its anchor, its words), comes from ReleaseLogs, so a log added is one entry.
type ReleaseLog struct {
	// File is its name in the release's directory.
	File string
	// Anchor, for a log a session follows past its switch (followOutput), is the session's
	// log's line where it stops for a part of this log, before the part's tag (AnchorLine), and
	// the heading --log shows over a part no anchor claims; "" for a log no session follows.
	Anchor string
	// Words name it in what a script says (for example "the server log's creation").
	Words string
	// Part names one of its parts in the line ending it (followOutput's fo_end).
	Part string
}

// ReleaseLogs are a release's logs in the order LogReadScript prints them: the session's log
// last, the one a save rewrites (LogSaveScript), so a read that found less of it than its size
// shifts no other part, and the tokens after the server's and the snapshot's logs, so each line
// read has its part's token, which is written before it.
var ReleaseLogs = []ReleaseLog{
	{File: ServerLogFile, Anchor: LogAnchor, Words: "the server log", Part: "the server's part"},
	{File: SnapshotLogFile, Anchor: SnapshotLogAnchor, Words: "the snapshot log", Part: "the snapshot's part"},
	{File: ProofsFile},
	{File: LogFile},
}

// LogFiles are ReleaseLogs' files, in their order.
var LogFiles = LogFilesBut()

// LogFilesBut are LogFiles but those named, in their order.
func LogFilesBut(names ...string) []string {
	var files []string
	for _, l := range ReleaseLogs {
		if !slices.Contains(names, l.File) {
			files = append(files, l.File)
		}
	}
	return files
}

// FollowedLogs are the ReleaseLogs a session follows past its switch (followOutput), each with
// its anchor, in their order.
func FollowedLogs() []ReleaseLog {
	var logs []ReleaseLog
	for _, l := range ReleaseLogs {
		if l.Anchor != "" {
			logs = append(logs, l)
		}
	}
	return logs
}

// releaseLog is the entry of ReleaseLogs for file, which a caller names by its constant.
func releaseLog(file string) ReleaseLog {
	for _, l := range ReleaseLogs {
		if l.File == file {
			return l
		}
	}
	panic("no release log " + file)
}

// creation is what a script says failed when it could not make the log (logMade).
func (l ReleaseLog) creation() string { return l.Words + "'s creation" }

// AnchorLine is the session's log's anchor for a part of l with tag (cutLog.at).
func (l ReleaseLog) AnchorLine(tag string) string { return l.Anchor + " " + tag }

// AnchorOf reads line as an anchor (AnchorLine): the followed log it names and the part's tag.
func AnchorOf(line string) (ReleaseLog, string, bool) {
	for _, l := range FollowedLogs() {
		if tag, ok := strings.CutPrefix(line, l.Anchor+" "); ok {
			return l, tag, true
		}
	}
	return ReleaseLog{}, "", false
}

// switchedTo reads SwitchMarker's rest (followOutput's, " <file> <tag>"): the followed log it
// names and the part's tag, none for a name no followed log has.
func switchedTo(rest string) (ReleaseLog, string, bool) {
	file, tag, _ := strings.Cut(strings.TrimSpace(rest), " ")
	for _, l := range FollowedLogs() {
		if l.File == file && tag != "" {
			return l, tag, true
		}
	}
	return ReleaseLog{}, "", false
}
