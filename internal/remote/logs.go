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
	return "set -eu\n" + basePrelude(t) + fmt.Sprintf(`d="$base/releases/"%s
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
// logs are all empty or not there has no log (a snapshot log is made
// empty before its tars start, all a release cut in its fetch may have).
func LogReadScript(t *Target, prefix string) string {
	s := "set -eu\n" + basePrelude(t)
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
		s += `f=$(ls -1t "$base"/releases/*/` + LogFile + ` "$base"/releases/*/` + ServerLogFile + ` 2>/dev/null | while IFS= read -r lr_f; do if [ -s "$lr_f" ]; then printf '%s\n' "$lr_f"; break; fi; done) || true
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

// LogFiles are the files LogReadScript prints, in order: the session's log last, the one a
// save rewrites (LogSaveScript), so a read that found less of it than its size shifts no other
// part, and the tokens after the server's and the snapshot's logs, so each line read has its
// part's token, which is written before it.
var LogFiles = []string{ServerLogFile, SnapshotLogFile, ProofsFile, LogFile}

// LogFilesBut are LogFiles but those named, in their order: a list of a release's logs derived
// from the one list, so a log added is one edit.
func LogFilesBut(names ...string) []string {
	var files []string
	for _, f := range LogFiles {
		if !slices.Contains(names, f) {
			files = append(files, f)
		}
	}
	return files
}
