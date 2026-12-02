package setup

import (
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
)

// Bug (review round 2): the rotation's text leaves `extension` to the server's logrotate.conf,
// the one directive that names the rotated files it does not set. With a global
// `extension .log` there, logrotate 3.22.0 (tried on Debian 13 and Ubuntu 26.04, devopsy's
// text as written) rotates the log to activity.1.log, then activity.2.log.gz: the reader
// never opens them (activity.ReadSince: path.N, path.N.gz), and lastaction's glob
// (activity.log.*) never gives them to root, so they stay the deploy user's, which truncated
// one. logrotate has no `noextension`: only an `extension` of the log's own block undoes a
// global one, one the log's name does not end with (`extension ""` was tried, and gave
// activity.log.1 again).
func TestLogrotateTextSetsTheRotatedFilesExtension(t *testing.T) {
	t.Parallel()
	text := LogrotateText("deploy", "adm", 10<<20, 366)
	_, block, ok := strings.Cut(text, activity.Path+" {\n")
	if !ok {
		t.Fatalf("no block for the log in:\n%s", text)
	}
	// The block's directives, before its first script.
	block, _, _ = strings.Cut(block, "\tprerotate\n")
	for _, line := range strings.Split(block, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || f[0] != "extension" {
			continue
		}
		if len(f) != 2 {
			t.Fatalf("extension takes one word: %q", line)
		}
		if ext := strings.Trim(f[1], `"'`); ext != "" && strings.HasSuffix(activity.Path, ext) {
			t.Errorf("%q: the log's name ends with it, so its rotated files keep it after their number", line)
		}
		return
	}
	t.Errorf("no extension directive in the log's block, so a global one in the server's logrotate.conf names the rotated files:\n%s", text)
}
