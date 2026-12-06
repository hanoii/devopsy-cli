package remote

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// BUG (review 6): a signal is trapped to exit, and nothing holds the next one off while the
// run puts the drop-in back. drop_in_back clears $pending before it has put anything back, so
// a signal that lands while its mv runs (the try's own put-back, or the pieces' run's after
// sshd refuses devopsy's drop-in) ends the run with the drop-in back and sshd_config.d's time
// left at now: the read then takes sshd for behind a config that is as sshd read it,
// --server-info and add warn of it, and the next setup reloads sshd for nothing. And a second
// signal while the first one's end puts the drop-in back (Ctrl-C twice, a stop's SIGTERM
// after a hangup) exits inside the EXIT trap, which skips the rest of it: the directory's time
// again, and the run's own file beside sshd's config left in /etc/ssh. A put-back once
// started, and the end's removals after it, finish whatever signal comes.
func TestDoorDropInFinishesItsPutBackUnderASignal(t *testing.T) {
	t.Parallel()
	const admins = "# the admin's\nMatch Group devopsy-projects\n\tAuthorizedKeysFile none\n"
	type run struct {
		sshd string
		run  func(t *testing.T, host, bin string) (string, int)
	}
	runs := map[string]run{
		"the try, sshd refusing another file":              {refusesAnotherFile, tryRun},
		"the pieces' run, sshd refusing devopsy's drop-in": {refusesDevopsysDropIn, dropInRun},
	}
	// The moves onto the drop-in a SIGTERM reaches the run after: put's is the first, the
	// put-back's the second.
	for at, when := range map[string]string{
		"2":   "a signal during the put-back",
		"1 2": "a signal after the write, and another during the end's put-back",
	} {
		for who, c := range runs {
			name := who + ", " + when
			host, bin := sshdHost(t, c.sshd, time.Now().Add(-time.Hour))
			if err := os.MkdirAll(filepath.Join(host, "run", "sshd"), 0o755); err != nil {
				t.Fatal(err)
			}
			drop := filepath.Join(host, DoorSSHDropIn)
			dir := filepath.Dir(drop)
			write(t, drop, admins)
			// The drop-in and its directory as sshd read them, before its pid file.
			past := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
			for _, p := range []string{drop, dir} {
				if err := os.Chtimes(p, past, past); err != nil {
					t.Fatal(err)
				}
			}
			// mv's last argument is where it moves to, whatever options come before.
			mvs := filepath.Join(host, "mvs")
			writeFakes(t, bin, map[string]string{"mv": `for to; do :; done
case $to in
  ` + Quote(drop) + `)
    n=$(cat ` + Quote(mvs) + ` 2>/dev/null || echo 0); n=$((n + 1)); echo "$n" >` + Quote(mvs) + `
    PATH=/usr/bin:/bin mv "$@" || exit
    case " ` + at + ` " in *" $n "*) kill -TERM "$PPID" ;; esac
    exit 0 ;;
esac
PATH=/usr/bin:/bin exec mv "$@"`})
			out, code := c.run(t, host, bin)
			// The control: the drop-in was written and put back, each move once.
			if n := strings.TrimSpace(readFile(mvs)); n != "2" || code == 0 || readFile(drop) != admins {
				t.Fatalf("%s: the drop-in not written and put back (%s moves, exit %d): %q\n%s", name, n, code, readFile(drop), out)
			}
			if fi, err := os.Stat(dir); err != nil || !fi.ModTime().Equal(past) {
				t.Errorf("%s: the drop-in is back, and %s's time is not: %v, want %v (%v), which reads as an sshd behind its config (exit %d):\n%s",
					name, filepath.Dir(DoorSSHDropIn), fi.ModTime(), past, err, code, out)
			}
			if left, _ := filepath.Glob(filepath.Join(host, SSHDBeside) + ".*"); len(left) != 0 {
				t.Errorf("%s: the run left its own files beside sshd's config: %v (exit %d)\n%s", name, left, code, out)
			}
		}
	}
}

// BUG (review 6): $pending is set before the drop-in's write, and the run's end puts the
// drop-in back whenever it is set, whether the write landed or not. A drop-in the run cannot
// replace (one made immutable to keep an edit, an sshd_config.d it may not write in) fails
// put's mv, rightly said as not written, the admin's still in place; the end then moves the
// copy kept beside sshd's config back over it, fails the same way, says "the one there before
// is kept as /etc/ssh/.devopsy-drop-in.XXXXXX, devopsy's in its place", which it is not, and
// leaves that copy there: one more in /etc/ssh with every setup, each named by an error that
// reads as a drop-in swapped. Nothing went in, so there is nothing to put back or to keep.
func TestDoorDropInKeepsNoCopyOfADropInItDidNotReplace(t *testing.T) {
	t.Parallel()
	const admins = "# the admin's\nMatch Group devopsy-projects\n\tAuthorizedKeysFile none\n"
	for name, c := range map[string]struct {
		sshd string
		run  func(t *testing.T, host, bin string) (string, int)
	}{
		"the try, sshd refusing another file": {refusesAnotherFile, tryRun},
		"the pieces' run":                     {`case $1 in -T) echo "pidfile /run/sshd.pid" ;; esac`, dropInRun},
	} {
		host, bin := sshdHost(t, c.sshd, time.Now().Add(-time.Hour))
		if err := os.MkdirAll(filepath.Join(host, "run", "sshd"), 0o755); err != nil {
			t.Fatal(err)
		}
		drop := filepath.Join(host, DoorSSHDropIn)
		write(t, drop, admins)
		// No move onto the drop-in goes, as onto an immutable file.
		writeFakes(t, bin, map[string]string{"mv": `for to; do :; done
case $to in
  ` + Quote(drop) + `) echo "mv: cannot move to '$to': Operation not permitted" >&2; exit 1 ;;
esac
PATH=/usr/bin:/bin exec mv "$@"`})
		out, code := c.run(t, host, bin)
		// The control: the write failed as one not written, the admin's drop-in untouched.
		if code != RootPutUnwritten || readFile(drop) != admins {
			t.Fatalf("%s: the control, a drop-in not written (%d): %q\n%s", name, code, readFile(drop), out)
		}
		if left, _ := filepath.Glob(filepath.Join(host, SSHDBeside) + ".*"); len(left) != 0 {
			t.Errorf("%s: the drop-in was never replaced, and the run left a copy of it beside sshd's config, said as devopsy's in its place: %v\n%s", name, left, out)
		}
	}
}

// BUG (review 6): put and the put-back move onto the drop-in's path with a plain mv, which
// moves into a directory where the path names one through a link: a drop-in that is a link to
// a directory (a tool's directory of settings linked under that name, an admin's mistake)
// reads as one that differs, and the pieces' run moves devopsy's text into that directory
// under put's temporary name, says it wrote the drop-in, checks and reloads an sshd whose
// config holds nothing of devopsy's, and says sshd now reads it; the try moves the link it
// kept in after it, and says devopsy changed nothing. The link stays where it was, and each
// run leaves its files in a directory that is not devopsy's. A move onto the drop-in replaces
// the entry at its path, whatever that entry names (mv -T).
func TestDoorDropInMovesNothingIntoADirectoryTheDropInLinksTo(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		sshd string
		run  func(t *testing.T, host, bin string) (string, int)
	}{
		"the try, sshd refusing another file": {refusesAnotherFile, tryRun},
		"the pieces' run":                     {`case $1 in -T) echo "pidfile /run/sshd.pid" ;; esac`, dropInRun},
	} {
		host, bin := sshdHost(t, c.sshd, time.Now().Add(-time.Hour))
		if err := os.MkdirAll(filepath.Join(host, "run", "sshd"), 0o755); err != nil {
			t.Fatal(err)
		}
		drop := filepath.Join(host, DoorSSHDropIn)
		site := filepath.Join(host, "etc", "ssh", "site.d")
		if err := os.Mkdir(site, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../site.d", drop); err != nil {
			t.Fatal(err)
		}
		out, code := c.run(t, host, bin)
		in, err := os.ReadDir(site)
		if err != nil {
			t.Fatalf("%s: the directory the drop-in linked to: %v\n%s", name, err, out)
		}
		var names []string
		for _, e := range in {
			names = append(names, e.Name())
		}
		if len(names) != 0 {
			fi, _ := os.Lstat(drop)
			t.Errorf("%s: the run moved its files into the directory the drop-in links to, the drop-in still %v: %v (exit %d)\n%s", name, fi.Mode(), names, code, out)
		}
	}
}
