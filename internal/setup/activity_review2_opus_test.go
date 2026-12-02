package setup

import (
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
)

// Review round 2 (Opus), a bug: the rotation's text pins the directives of a server's
// logrotate.conf that name the rotated files but extension. A global `extension .log` (an
// admin's, for every *.log) makes logrotate 3.22 (Debian 13, tried) name them
// activity.1.log, activity.2.log.gz: the reader's glob and lastaction's, activity.log.*, find
// none of them, so --activity --since leaves out their lines unsaid (no file listed as
// unread), and the rotated files stay the deploy user's, which it can rewrite (tried:
// `echo forged >>activity.1.log` as the deploy user went through). An extension the log's name
// does not end with (tried: `extension .devopsy-none`) keeps the files at activity.log.N and
// activity.log.N.gz whatever logrotate.conf says.
func TestLogrotateTextPinsTheExtension(t *testing.T) {
	t.Parallel()
	text := LogrotateText("deploy", "adm", 10<<20, 366)
	ext := ""
	for _, l := range strings.Split(text, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(l), "extension "); ok {
			ext = strings.TrimSpace(v)
		}
	}
	if ext == "" || strings.HasSuffix(activity.Path, ext) {
		t.Errorf("no extension the log's name does not end with (%q), so logrotate.conf's renames the rotated files:\n%s", ext, text)
	}
}
