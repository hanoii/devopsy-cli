package setup

import (
	"strings"
	"testing"
)

// The rotation's text: monthly or past max_size, rotate counted in days as maxage is, so
// maxage alone removes; the new log the deploy user's in its group, the flag lifted and set
// again only where the filesystem keeps one, and the rotated files given to root.
func TestLogrotateText(t *testing.T) {
	t.Parallel()
	got := LogrotateText("deploy", "adm", 10<<20, 366, true)
	for _, want := range []string{Header + "\n", "/var/log/devopsy/activity.log {\n", "\tmonthly\n", "\tmaxsize 10485760\n", "\tmaxage 366\n", "\trotate 366\n",
		"\tcompress\n", "\tcreate 0640 deploy adm\n", "\tprerotate\n\t\tchattr -a /var/log/devopsy/activity.log 2>/dev/null || :\n\tendscript\n",
		"\tpostrotate\n\t\tchattr +a /var/log/devopsy/activity.log\n\tendscript\n", "\t\t\tchown root:adm \"$f\" && chmod 0640 \"$f\"\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in:\n%s", want, got)
		}
	}
	if strings.Count(got, "{") != 1 || strings.Count(got, "}") != 1 || strings.Count(got, "endscript") != 3 {
		t.Errorf("unbalanced:\n%s", got)
	}
	if no := LogrotateText("deploy", "1000", 1<<20, 30, false); strings.Contains(no, "chattr") || !strings.Contains(no, "\tcreate 0640 deploy 1000\n") || !strings.Contains(no, "\trotate 30\n") {
		t.Errorf("without the flag:\n%s", no)
	}
}
