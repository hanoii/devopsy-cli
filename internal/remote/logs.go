package remote

import "fmt"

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
// written: the session's (LogFile), then LogServerPart and the server's
// (ServerLogFile), for the operator to join (joinLogs).
func LogReadScript(t *Target, prefix string) string {
	s := "set -eu\n" + basePrelude(t)
	if prefix == "" {
		s += `f=$(ls -1t "$base"/releases/*/` + LogFile + ` "$base"/releases/*/` + ServerLogFile + ` 2>/dev/null | head -n 1) || true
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
[ -f "$d/%s" ] || [ -f "$d/%s" ] || { devopsy --say error "release $r has no log"; exit 1; }
`, Quote(prefix), Quote(prefix), LogFile, ServerLogFile)
	}
	return s + `devopsy --say info "the logs in $d"
cat "$d/` + LogFile + `" 2>/dev/null || true
echo "` + LogServerPart + `"
cat "$d/` + ServerLogFile + `" 2>/dev/null || true
`
}
