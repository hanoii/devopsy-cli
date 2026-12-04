package setup

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// The rotation's text: monthly or past max_size, rotate counted in days as maxage is, so
// maxage alone removes; every directive that names, places, copies, mails or compresses the
// rotated files set here, so a server's logrotate.conf (a global dateext, olddir, zstd,
// extension .log, undone by an extension the log's name does not end with) never
// moves them from where the reader and lastaction find them (path.N, path.N.gz); the new log
// the deploy user's in its group, their names quoted for logrotate and for lastaction's shell
// (a name with a space or a quote stays one word); the flag lifted and set again whatever the server keeps,
// each a no-op where it keeps none, so the text never follows a read of the flag.
func TestLogrotateText(t *testing.T) {
	t.Parallel()
	got := LogrotateText("deploy", "adm", 10<<20, 366)
	for _, want := range []string{Header + "\n", "/var/lib/devopsy/activity.log {\n", "\tmonthly\n", "\tmaxsize 10485760\n", "\tmaxage 366\n", "\trotate 366\n",
		"\tstart 1\n", "\tnodateext\n", "\textension .devopsy\n", "\tnoolddir\n", "\tnocopy\n", "\tnocopytruncate\n", "\tnomail\n",
		"\tcompress\n", "\tdelaycompress\n", "\tcompresscmd gzip\n", "\tuncompresscmd gunzip\n", "\tcompressext .gz\n", "\tcompressoptions -6\n",
		"\tcreate 0640 \"deploy\" \"adm\"\n", "\tprerotate\n\t\tchattr -a /var/lib/devopsy/activity.log 2>/dev/null || :\n\tendscript\n",
		"\tpostrotate\n\t\tchattr +a /var/lib/devopsy/activity.log 2>/dev/null || :\n\tendscript\n", "\t\t\tchown 'root:adm' \"$f\" && chmod 0640 \"$f\"\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in:\n%s", want, got)
		}
	}
	if strings.Count(got, "{") != 1 || strings.Count(got, "}") != 1 || strings.Count(got, "endscript") != 3 {
		t.Errorf("unbalanced:\n%s", got)
	}
	if strings.HasSuffix(activity.Path, ".devopsy") {
		t.Errorf("the log's name ends with the extension it sets, which then moves after the number")
	}
	if other := LogrotateText("deploy", "1000", 1<<20, 30); !strings.Contains(other, "\tcreate 0640 \"deploy\" \"1000\"\n") || !strings.Contains(other, "\trotate 30\n") {
		t.Errorf("another group and age:\n%s", other)
	}
	if odd := LogrotateText("dep loy", "a'dm", 1<<20, 30); !strings.Contains(odd, "\tcreate 0640 \"dep loy\" \"a'dm\"\n") || !strings.Contains(odd, "\t\t\tchown 'root:a'\\''dm' \"$f\"") {
		t.Errorf("names with a space and a quote:\n%s", odd)
	}
}

// The rotation's create line names the deploy user and the log's group as words every logrotate
// reads as those names: logrotate before 3.22 (Debian 12's 3.21, Ubuntu 22.04's 3.19 and
// 24.04's 3.21) reads create's owner and group with sscanf's %s, quotes included.
//
// Bug: the create line quotes them ("deploy" "adm"), which logrotate 3.21 reads as the user
// '"deploy"': "unknown user", the log's block skipped, and `logrotate -d`, hostPut's check of
// the text, exits 1 there, so the rotation's step fails at every apply and the log is never
// rotated. Only 3.22 (Debian 13) strips the quotes.
func TestLogrotateCreateLineReadsOnEveryLogrotate(t *testing.T) {
	t.Parallel()
	if got := LogrotateText("deploy", "adm", 10<<20, 366); !strings.Contains(got, "\tcreate 0640 deploy adm\n") {
		t.Errorf("the create line is not the names bare, as logrotate before 3.22 reads them:\n%s", got)
	}
}

// lastaction, which logrotate runs as root, gives root the rotated files that are files and
// nothing a link in the log's directory names: a link there (planted before devopsy took the
// directory) would hand the file it names to the log's group.
func TestLogrotateLastactionTakesFilesAlone(t *testing.T) {
	t.Parallel()
	text := LogrotateText("deploy", "adm", 10<<20, 366)
	_, script, ok := strings.Cut(text, "\tlastaction\n")
	script, _, closed := strings.Cut(script, "\tendscript\n")
	if !ok || !closed {
		t.Fatalf("no lastaction script in:\n%s", text)
	}
	dir := t.TempDir()
	log := filepath.Join(dir, "log", "activity.log")
	victim := filepath.Join(dir, "shadow")
	rotated := log + ".1.gz"
	bin := filepath.Join(dir, "bin")
	for _, d := range []string{filepath.Dir(log), bin} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{victim, rotated} {
		if err := os.WriteFile(f, []byte("x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(victim, log+".2"); err != nil {
		t.Fatal(err)
	}
	// chown as root's goes through: the test's user can give no file to root.
	if err := testfile.Write(filepath.Join(bin, "chown"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// The log's directory in the script, however it names the rotated files in it.
	c := exec.Command("sh", "-c", strings.ReplaceAll(script, activity.Dir, filepath.Dir(log)))
	c.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("the script: %v\n%s", err, out)
	}
	mode := func(f string) os.FileMode {
		fi, err := os.Stat(f)
		if err != nil {
			t.Fatal(err)
		}
		return fi.Mode().Perm()
	}
	if got := mode(rotated); got != ActivityFileMode {
		t.Errorf("the rotated file is %04o, want %04o", got, ActivityFileMode)
	}
	if got := mode(victim); got != 0o600 {
		t.Errorf("a file a link in the log's directory names went from 0600 to %04o", got)
	}
}
