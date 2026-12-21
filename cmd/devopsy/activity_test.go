package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/setup"
)

// activityLines are the lines of the activity log under host, parsed.
func activityLines(t *testing.T, host string) []activity.Line {
	t.Helper()
	return activityLinesAt(t, filepath.Join(host, activity.Path))
}

// activityLinesAt are the lines of the log at path, parsed.
func activityLinesAt(t *testing.T, path string) []activity.Line {
	t.Helper()
	var ls []activity.Line
	for _, raw := range strings.Split(strings.TrimSpace(readString(path)), "\n") {
		if raw == "" {
			continue
		}
		var l activity.Line
		if err := json.Unmarshal([]byte(raw), &l); err != nil {
			t.Fatalf("%q: %v", raw, err)
		}
		ls = append(ls, l)
	}
	return ls
}

// modeOf is path's mode, its type included; 0 where it is missing.
func modeOf(path string) os.FileMode {
	fi, err := os.Lstat(path)
	if err != nil {
		return 0
	}
	return fi.Mode() & (os.ModeType | os.ModePerm)
}

// --server-setup makes the activity log: its directory 0751, the log 0640 and append-only, the
// projects' files' directory beside it 0700, the rotation's file devopsy's text, in the deploy user's own group on a server with no adm; its
// first line is the setup's own, naming what it changed. A second run changes nothing of it,
// sets no flag again, and, with nothing to apply, writes no line.
func TestServerSetupMakesTheActivityLog(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes", "--root", s.root)
	want := setup.LogrotateText(currentLogin().name, strconv.Itoa(os.Getgid()), remote.DefaultActivityMaxSize, remote.DefaultActivityMaxDays)
	if code != 0 || modeOf(filepath.Join(host, activity.Dir)) != os.ModeDir|0o751 || modeOf(filepath.Join(host, activity.Path)) != 0o640 ||
		!fileExists(filepath.Join(host, "append-only")) || readString(filepath.Join(host, setup.LogrotateFile)) != want ||
		!strings.Contains(out, "made /var/lib/devopsy/activity.log append-only") ||
		modeOf(filepath.Join(host, activity.ProjectsDir)) != os.ModeDir|setup.ProjectsDirMode || !strings.Contains(out, "made "+activity.ProjectsDir) {
		t.Fatalf("(%d):\n%s", code, out)
	}
	ls := activityLines(t, host)
	if len(ls) != 1 || ls[0].Kind != activity.KindServerSetup || ls[0].Result != activity.ResultOK || ls[0].V != binaryVersion(t) || ls[0].User != currentLogin().name ||
		!strings.Contains(strings.Join(ls[0].Changed, ","), setup.ItemActivity+","+setup.ItemRotation) || !remote.SyncIDPattern.MatchString(ls[0].Op) {
		t.Fatalf("its line: %+v", ls)
	}
	chattr := readString(filepath.Join(host, "chattr.log"))
	out, code = s.run(nil, "@devopsy@one:", "--server-setup", "--yes")
	ls = activityLines(t, host)
	if code != 0 || readString(filepath.Join(host, "chattr.log")) != chattr || strings.Contains(out, "warning: /var/lib") || len(ls) != 1 {
		t.Errorf("a second run (%d): %+v\n%s", code, ls, out)
	}
}

// On a server with adm, the log is adm's and the deploy user joins it, once; the rotation's
// file names adm. adm is a group of the test's user other than its own, which it may give a
// file to.
func TestServerSetupActivityLogJoinsAdm(t *testing.T) {
	t.Parallel()
	gid := ""
	if groups, err := os.Getgroups(); err == nil {
		for _, g := range groups {
			if g != os.Getgid() {
				gid = strconv.Itoa(g)
				break
			}
		}
	}
	if gid == "" {
		t.Skip("the test's user is in no group but its own, which a group other than its own needs")
	}
	s, host := setupServer(t)
	me := currentLogin().name
	write(t, filepath.Join(host, "etc", "group"), "adm:x:"+gid+":\n", 0o644)
	out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes", "--root", s.root)
	if code != 0 || readString(filepath.Join(host, "etc", "group")) != "adm:x:"+gid+":"+me+"\n" ||
		!strings.Contains(out, "added "+me+" to the adm group") || !strings.Contains(readString(filepath.Join(host, setup.LogrotateFile)), "create 0640 "+me+" adm\n") {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes"); code != 0 || strings.Contains(out, "adm group") {
		t.Errorf("a second run (%d):\n%s", code, out)
	}
}

// A server that keeps no append-only flag gets the log without it, said as info and never a
// failure, and chattr is never asked to set it: a filesystem with no such flag, and a server
// whose root is no root to the kernel (itself a container's, its uid map another), whose
// chattr +a the kernel refuses. A second run finds nothing to change.
func TestServerSetupActivityLogWithoutTheFlag(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		env  []string
		host func(host string)
	}{
		"its filesystem keeps none": {env: []string{"FAKE_NOFLAG=1"}},
		"its root is a user namespace's": {host: func(host string) {
			if err := os.MkdirAll(filepath.Join(host, "proc", "self"), 0o755); err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(host, "proc", "self", "uid_map"), "         0     100000      65536\n", 0o644)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, host := setupServer(t)
			if c.host != nil {
				c.host(host)
			}
			out, code := s.run(c.env, "@devopsy@one:", "--server-setup", "--yes", "--root", s.root)
			if code != 0 || !fileExists(filepath.Join(host, activity.Path)) || strings.Contains(readString(filepath.Join(host, "chattr.log")), "+a") {
				t.Errorf("(%d), chattr asked %q:\n%s", code, readString(filepath.Join(host, "chattr.log")), out)
			}
			if out, code := s.run(c.env, "@devopsy@one:", "--server-setup", "--yes"); code != 0 || !strings.Contains(out, "nothing to change") {
				t.Errorf("a second run (%d):\n%s", code, out)
			}
		})
	}
}

// Without chattr, the rotation alone is refused with its fix, said once and never also as a
// tool missing; the log is made all the same, without the flag, and the run fails as a refusal
// does.
func TestServerSetupActivityRotationRefusedWithoutItsTools(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	bin := filepath.Join(filepath.Dir(s.root), "bin")
	out, code := s.run([]string{"PATH=" + pathWithout(t, bin, "chattr")}, "@devopsy@one:", "--server-setup", "--yes", "--root", s.root)
	// Its words say what goes without it: the flag too, which nothing else says.
	if code != 1 || strings.Count(out, "no chattr on this server: the activity log is neither append-only nor rotated") != 1 || strings.Contains(out, "the server has no chattr") ||
		fileExists(filepath.Join(host, setup.LogrotateFile)) || !fileExists(filepath.Join(host, activity.Path)) || fileExists(filepath.Join(host, "append-only")) ||
		strings.Contains(out, "did not hold") {
		t.Errorf("(%d):\n%s", code, out)
	}
}

// An upgrade that replaced devopsy writes the upgrade's line, from the devopsy it replaced to
// this one; one that replaced none applies as --server-setup does, and its line says so. The
// same refusal before anything changed (Docker not answering) is refused on both, as on
// --server-setup's own.
func TestUpgradeWritesItsLine(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	write(t, filepath.Join(filepath.Dir(s.root), "home", setup.RecordFile), "devopsy: 0.1.0\n", 0o600)
	out, code := s.run(nil, remote.ServerSetupFlag, "apply", "--upgrade", "--upgraded-from=0.1.0")
	ls := activityLines(t, host)
	if code != 0 || len(ls) != 1 || ls[0].Kind != activity.KindUpgrade || ls[0].Was != "0.1.0" || ls[0].V != binaryVersion(t) ||
		!strings.HasPrefix(ls[0].Msg, "devopsy upgraded from 0.1.0 to "+binaryVersion(t)) {
		t.Fatalf("(%d): %+v\n%s", code, ls, out)
	}
	write(t, filepath.Join(host, "docker-down"), "", 0o644)
	for _, c := range []struct {
		args []string
		kind string
	}{
		{[]string{"apply", "--upgrade", "--upgraded-from=0.1.0"}, activity.KindUpgrade},
		{[]string{"apply", "--upgrade"}, activity.KindServerSetup},
		{[]string{"apply"}, activity.KindServerSetup},
	} {
		out, code := s.run(nil, append([]string{remote.ServerSetupFlag}, c.args...)...)
		ls := activityLines(t, host)
		if last := ls[len(ls)-1]; last.Kind != c.kind || last.Result != activity.ResultRefused {
			t.Errorf("%v, Docker not answering (%d): %+v\n%s", c.args, code, last, out)
		}
	}
}

// --server-info shows the log's size, and W0016 while lines are counted, with the setup's fix,
// the log gone included (W0016's first cause); the fix puts the log back and writes its line,
// which ends the warning, and never a project's file's, which only that file's next line ends.
// It counts the last day's errors and warnings by their syslog copy as info, the server's log's
// and a project's file's, with --activity as its hint, and says nothing of a day with none.
func TestServerInfoSaysTheActivityLog(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes", "--root", s.root); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	// Its exit as it is with no count (3 where the machine lacks a tool, as macOS does), which
	// the count, info, leaves as it is.
	out, was := s.run(nil, "@devopsy@one:", "--server-info")
	if strings.Contains(out, "in the last day") {
		t.Errorf("a day of info lines alone (%d):\n%s", was, out)
	}
	at := func(ago time.Duration) string { return activity.Time(time.Now().Add(-ago)) }
	appendTo := func(path string, lines ...string) {
		t.Helper()
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if _, err := f.WriteString(strings.Join(lines, "\n") + "\n"); err != nil {
			t.Fatal(err)
		}
	}
	appendTo(filepath.Join(host, activity.Path),
		`{"t":"`+at(48*time.Hour)+`","kind":"release","phase":"end","env":"shop/prod","result":"failed"}`,
		`{"t":"`+at(time.Hour)+`","kind":"release","phase":"end","env":"shop/prod","result":"failed"}`,
		`{"t":"`+at(time.Hour)+`","kind":"rollback","phase":"end","env":"shop/prod","result":"ok"}`,
		`{"t":"`+at(time.Minute)+`","kind":"sync","phase":"end","env":"shop/dev","result":"cut"}`)
	appendTo(filepath.Join(host, activity.ProjectsDir, "shop1.log"),
		`{"t":"`+at(time.Minute)+`","as":"shop1","kind":"door-refused","phase":"note","asked":"up","code":"W0013"}`)
	if out, code := s.run(nil, "@devopsy@one:", "--server-info"); code != was ||
		!strings.Contains(strings.Join(strings.Fields(out), " "), "activity log: 1 error and 2 warnings in the last day") ||
		!strings.Contains(out, "devopsy @devopsy@one: --activity") {
		t.Errorf("a day with an error and two warnings (%d):\n%s", code, out)
	}
	write(t, filepath.Join(filepath.Dir(s.root), "home", activityUnwritten), "x", 0o600)
	out, _ = s.run(nil, "@devopsy@one:", "--server-info")
	if !strings.Contains(out, "activity log /var/lib/devopsy/activity.log, ") || !strings.Contains(out, "W0016: an activity file on the server does not take devopsy's lines") ||
		!strings.Contains(out, "lines of devopsy's not taken since the last one it took: 1,") {
		t.Errorf("%s", out)
	}
	if err := os.Remove(filepath.Join(host, activity.Path)); err != nil {
		t.Fatal(err)
	}
	if out, _ := s.run(nil, "@devopsy@one:", "--server-info"); !strings.Contains(out, "W0016") {
		t.Errorf("no W0016 with the log gone:\n%s", out)
	}
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes"); code != 0 {
		t.Fatalf("its fix (%d):\n%s", code, out)
	}
	if out, _ := s.run(nil, "@devopsy@one:", "--server-info"); strings.Contains(out, "W0016") {
		t.Errorf("W0016 after its fix, on a log that takes lines:\n%s", out)
	}
	// A count alone: the fix writes its line and says the log takes lines again. A project's
	// file's count is its own, named by its project and its file, and the server's log taking a
	// line leaves it.
	write(t, filepath.Join(filepath.Dir(s.root), "home", activityUnwritten), "xx", 0o600)
	project := filepath.Join(filepath.Dir(s.root), "home", activityUnwritten+"-shop1")
	write(t, project, "xxx", 0o600)
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes"); code != 0 || !strings.Contains(out, "it takes devopsy's lines again, 2 of them lost before it") {
		t.Errorf("its fix of a count alone (%d):\n%s", code, out)
	}
	if out, _ := s.run(nil, "@devopsy@one:", "--server-info"); strings.Count(out, "W0016") != 1 || !strings.Contains(out, "project shop1's activity file ("+activity.ProjectFile(activity.ProjectsDir, "shop1")+")") || !strings.Contains(out, activityUnwritten+"-shop1\n") {
		t.Errorf("a project's count after the server's log took a line, want it alone warned:\n%s", out)
	}
	os.Remove(project)
	// A log that takes no line still (here a pipe, which it refuses, with the sysctl file to
	// put back so the apply runs): the fix says W0016 stands, its own line not taken either.
	write(t, filepath.Join(filepath.Dir(s.root), "home", activityUnwritten), "xx", 0o600)
	if err := os.Remove(filepath.Join(host, setup.SysctlFile)); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(host, activity.Path)); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(host, activity.Path), 0o640); err != nil {
		t.Fatal(err)
	}
	if out, _ := s.run(nil, "@devopsy@one:", "--server-setup", "--yes"); !strings.Contains(out, "this apply's line was not taken either") {
		t.Errorf("W0016 unsaid after a fix whose line was lost too:\n%s", out)
	}
}

// shortDir is a directory of the test's own short enough to hold a socket, whose path is capped
// near 100 bytes, which a t.TempDir() nears.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "dvs")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// --server-info says what becomes of the log's copy to syslog, on a server set up (one never
// set up writes no log, and has no copy to speak of), by what is at the host's /dev/log: copied to a datagram socket, not copied with nothing there or a stream socket there,
// or with activity: syslog false; a socket nothing listens on is W0019, in --server-setup too,
// with its fix. A host root too long for a socket's address is one with nothing there, never
// W0019. The host is reached through a link in a short directory of the test's own:
// a socket's path is capped near 100 bytes.
func TestServerInfoSaysTheSyslogCopy(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	short := shortDir(t)
	for _, name := range []string{"h", strings.Repeat("x", 120)} {
		if err := os.Symlink(host, filepath.Join(short, name)); err != nil {
			t.Fatal(err)
		}
	}
	at := []string{remote.HostRootEnv + "=" + filepath.Join(short, "h")}
	sock := filepath.Join(short, "h", activity.SyslogPath)
	if err := os.MkdirAll(filepath.Dir(sock), 0o755); err != nil {
		t.Fatal(err)
	}
	// What it said, its lines' wrapping undone.
	info := func(env []string) string {
		t.Helper()
		out, _ := s.run(env, "@devopsy@one:", "--server-info")
		return strings.Join(strings.Fields(out), " ")
	}
	const w0019 = "W0019: nothing listens at /dev/log, so the activity log is not copied to syslog"
	// Never set up, the server writes no log: no copy to speak of, a dead socket there or not.
	dead, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: sock, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	dead.Close()
	if out := info(at); !strings.Contains(out, "never set up by devopsy") || strings.Contains(out, "syslog") || strings.Contains(out, "W0019") {
		t.Errorf("never set up:\n%s", out)
	}
	os.Remove(sock)
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes", "--root", s.root); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if out := info(at); !strings.Contains(out, "activity log not copied to syslog: no socket at /dev/log") || strings.Contains(out, "W0019") {
		t.Errorf("nothing there:\n%s", out)
	}
	if out := info([]string{remote.HostRootEnv + "=" + filepath.Join(short, strings.Repeat("x", 120))}); !strings.Contains(out, "activity log not copied to syslog: no socket at /dev/log") || strings.Contains(out, "W0019") {
		t.Errorf("a host root too long for a socket:\n%s", out)
	}
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	if out := info(at); !strings.Contains(out, "activity log not copied to syslog: the socket at /dev/log takes no datagrams") {
		t.Errorf("a stream socket:\n%s", out)
	}
	ln.Close()
	os.Remove(sock)
	c, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: sock, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	if out := info(at); !strings.Contains(out, "activity log copied to syslog (/dev/log)") || strings.Contains(out, "W0019") {
		t.Errorf("a datagram socket:\n%s", out)
	}
	// Its listener gone, the socket's file left: nothing listens.
	c.Close()
	for _, args := range [][]string{{"--server-info"}, {"--server-setup"}} {
		out, _ := s.run(at, append([]string{"@devopsy@one:"}, args...)...)
		out = strings.Join(strings.Fields(out), " ")
		if !strings.Contains(out, w0019) || !strings.Contains(out, "systemd-journald-dev-log.socket") || !strings.Contains(out, "activity: syslog: false") {
			t.Errorf("%s, nothing listening:\n%s", args[0], out)
		}
	}
	config := filepath.Join(filepath.Dir(s.root), "home", "config.yaml")
	write(t, config, readString(config)+"activity:\n  syslog: false\n", 0o644)
	if out := info(at); !strings.Contains(out, "activity log not copied to syslog: the deploy user's config.yaml sets activity: syslog: false") || strings.Contains(out, "W0019") {
		t.Errorf("syslog: false:\n%s", out)
	}
}

// A line the server's devopsy writes is copied to the socket at its host's /dev/log as the log
// holds it (activity.Datagram), its header's pid its writer's; with activity: syslog false in
// the deploy user's config the line is written all the same and no copy is sent. The host is
// reached through a link in a short directory, as TestServerInfoSaysTheSyslogCopy's.
func TestTheServersLinesReachSyslog(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	link := filepath.Join(shortDir(t), "h")
	if err := os.Symlink(host, link); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(link, activity.SyslogPath)
	if err := os.MkdirAll(filepath.Dir(sock), 0o755); err != nil {
		t.Fatal(err)
	}
	c, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: sock, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	log := filepath.Join(host, activity.Path)
	// wrote runs a command that writes one line, and is that line as the log holds it.
	wrote := func() string {
		t.Helper()
		before := readString(log)
		if out, code := s.run([]string{"SHELL=/usr/bin/true", remote.HostRootEnv + "=" + link}, "@devopsy@one:", "--shell-host"); code != 0 {
			t.Fatalf("(%d):\n%s", code, out)
		}
		line := strings.TrimPrefix(readString(log), before)
		if strings.Count(line, "\n") != 1 {
			t.Fatalf("the log took %q", line)
		}
		return line
	}
	// copied is the datagram the socket holds, "" for none: a copy is sent before its writer
	// ends, so one sent is there once the command returned.
	copied := func() string {
		_ = c.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
		buf := make([]byte, 2*activity.MaxDatagram)
		n, _ := c.Read(buf)
		return string(buf[:n])
	}
	line, got := wrote(), copied()
	m := regexp.MustCompile(`^<14>devopsy\[([0-9]+)\]: `).FindStringSubmatch(got)
	if m == nil {
		t.Fatalf("the line's copy: %q", got)
	}
	pid, _ := strconv.Atoi(m[1])
	if want := string(activity.Datagram([]byte(line), true, pid)); got != want {
		t.Errorf("the copy\n%s\nwant\n%s", got, want)
	}
	config := filepath.Join(filepath.Dir(s.root), "home", remote.ConfigFile)
	write(t, config, readString(config)+"activity:\n  syslog: false\n", 0o644)
	wrote()
	if got := copied(); got != "" {
		t.Errorf("syslog: false, a copy sent: %q", got)
	}
}

// --activity lists the server's lines, its JSON the lines as the log holds them, with the
// projects' files' lines among them by time; a server with no log says so and fails.
func TestActivityReadsTheServersLog(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	if out, code := s.run(nil, "@devopsy@one:", "--activity"); code != 1 || !strings.Contains(out, "this server has no activity log") {
		t.Fatalf("no log (%d):\n%s", code, out)
	}
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes", "--root", s.root); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	out, code := s.run(nil, "@devopsy@one:", "--activity", "--json")
	if code != 0 || strings.TrimSpace(out) != strings.TrimSpace(readString(filepath.Join(host, activity.Path))) {
		t.Errorf("--json (%d):\n%s", code, out)
	}
	// A project's line, older than the setup's: shown before it.
	door := `{"t":"` + time.Now().Add(-time.Hour).UTC().Format(activity.TimeFormat) + `","as":"devopsy-shop","project":"00000000000000aa","kind":"compose","phase":"exec","env":"shop/prod","verb":"up","user":"devopsy"}`
	write(t, activity.ProjectFile(filepath.Join(host, activity.ProjectsDir), "00000000000000aa"), door+"\n", 0o600)
	out, code = s.run(nil, "@devopsy@one:", "--activity", "--json")
	if code != 0 || strings.TrimSpace(out) != door+"\n"+strings.TrimSpace(readString(filepath.Join(host, activity.Path))) {
		t.Errorf("--json with a project's line (%d):\n%s", code, out)
	}
	// A project's file that does not read: said apart from the log's rotated files, the rest read.
	unreadable := activity.ProjectFile(filepath.Join(host, activity.ProjectsDir), "00000000000000aa")
	if err := os.Chmod(unreadable, 0); err != nil {
		t.Fatal(err)
	}
	if os.Getuid() != 0 {
		out, code = s.run(nil, "@devopsy@one:", "--activity")
		if code != 0 || !strings.Contains(out, "these projects' activity files could not be read, their lines left out: "+unreadable) || strings.Contains(out, "rotated files") {
			t.Errorf("a project's file unread (%d):\n%s", code, out)
		}
	}
	if err := os.Remove(unreadable); err != nil {
		t.Fatal(err)
	}
	// A line cut short, and the line appended after it: every line --json prints parses, the
	// piece as an object of the reader's own holding its bytes, the line after it whole.
	logged := strings.Split(strings.TrimSpace(readString(filepath.Join(host, activity.Path))), "\n")
	whole := logged[len(logged)-1]
	cut := whole[:len(whole)/2]
	f, err := os.OpenFile(filepath.Join(host, activity.Path), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString(cut + whole + "\n")
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	out, code = s.run(nil, "@devopsy@one:", "--activity", "--json")
	lines := strings.Split(strings.TrimSpace(out), "\n")
	var got map[string]any
	if code != 0 || len(lines) < 3 || json.Unmarshal([]byte(lines[len(lines)-2]), &got) != nil || got["unparsed"] != cut || lines[len(lines)-1] != whole {
		t.Errorf("--json after a line cut short (%d), want the piece as {\"unparsed\":...} and the line after it whole:\n%s", code, out)
	}
	out, code = s.run(nil, "@devopsy@one:", "--activity", "--since", "2h")
	if code != 0 || !strings.Contains(out, "(server)") || !strings.Contains(out, "server-setup") || !strings.Contains(out, "the server's setup applied: ") {
		t.Errorf("(%d):\n%s", code, out)
	}
	// Its words: an age it cannot read, an age missing, and --json beside --borders, each a
	// usage error.
	for _, args := range [][]string{{"--since", "soon"}, {"--since"}, {"--json", "--borders"}, {"--since", "1d", "--later"}} {
		if out, code := s.run(nil, append([]string{"@devopsy@one:", "--activity"}, args...)...); code != 2 {
			t.Errorf("%v (%d):\n%s", args, code, out)
		}
	}
}

// An environment's address lists its lines alone; a line that does not parse shows as it is,
// quoted; every cell goes through report.Copyable. A project user's line is its user's, whoever a
// session says ran it.
func TestActivityViewLines(t *testing.T) {
	t.Parallel()
	es := activityEntries(`{"t":"2026-12-01T14:02:11.412Z","op":"1.aaaaaa","kind":"server-setup","phase":"end","result":"ok","user":"devopsy","msg":"the server's setup applied, nothing to change"}
{"t":"2026-12-01T14:03:00.000Z","op":"2.bbbbbb","kind":"release","phase":"end","result":"failed","env":"shop/prod","by":"ci\u001b[31m","msg":"x"}
not json` + "\x1b" + `
{"t":"2026-12-01T14:04:00.000Z","kind":"compose","phase":"exec","env":"shop/dev","user":"devopsy","as":"devopsy-shop","by":"admin"}
{"t":"2026-12-01T14:05:00.000Z","kind":"compose","phase":"exec","env":"shop/dev","user":"devopsy","as":"devopsy-shop"}
{"t":"2026-12-01T14:07:00.000Z","as":"devopsy-shop","kind":"not-written","phase":"note","env":"shop/","capped":"compose","verb":"up","user":"devopsy","msg":"lines past the hour's activity-lines not written: compose up"}
`)
	// Its project's level's lines with it: the door's line past the hour's.
	if got := envLines(es, "shop/prod"); len(got) != 2 || got[0].Line.Kind != "release" || got[1].Line.Kind != activity.KindNotWritten {
		t.Errorf("an environment's lines: %+v", got)
	}
	g := activityGrid(es, time.UTC, false).String()
	// A project user's line is that user's, whatever a session claimed of who ran it.
	if who := []string{lineCells(es[3], time.UTC)[5], lineCells(es[4], time.UTC)[5]}; who[0] != "devopsy-shop" || who[1] != "devopsy-shop" {
		t.Errorf("a project user's lines are of %q", who)
	}
	// A project's level shows as the project alone, the line's env as written; an instance's
	// level keeps its slash, which tells it from an environment.
	if place := lineCells(es[5], time.UTC)[1]; place != "shop" || es[5].Line.Env != "shop/" {
		t.Errorf("the door's line past the hour's lines is of %q (env %q), want its project alone", place, es[5].Line.Env)
	}
	if place := placeOf("shop/eu/"); place != "shop/eu/" {
		t.Errorf("an instance's level shows as %q, want shop/eu/", place)
	}
	if !strings.Contains(g, "2026-12-01 14:02:11  (server)") || !strings.Contains(g, `ci\x1b[31m`) || !strings.Contains(g, `not json\x1b`) || strings.Contains(g, "\x1b") {
		t.Errorf("%s", g)
	}
}

// The client's address from SSH_CONNECTION, an IPv6 one in brackets; none from what is not one.
func TestSSHFrom(t *testing.T) {
	t.Parallel()
	for conn, want := range map[string]string{
		"203.0.113.7 51544 10.0.0.2 22":    "203.0.113.7:51544",
		"2001:db8::1 51544 2001:db8::2 22": "[2001:db8::1]:51544",
		"":                                 "", "x 1 y 22": "", "203.0.113.7 99999 10.0.0.2 22": "", "203.0.113.7 51544": "",
	} {
		if got := sshFrom(conn); got != want {
			t.Errorf("%q: %q, want %q", conn, got, want)
		}
	}
}

// A rotation's file logrotate's check refuses is not put, and the run fails; the log is made
// all the same.
func TestServerSetupActivityRotationRefusedByItsCheck(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	out, code := s.run([]string{"FAKE_BAD_ROTATE=1"}, "@devopsy@one:", "--server-setup", "--yes", "--root", s.root)
	if code != 1 || fileExists(filepath.Join(host, setup.LogrotateFile)) || !fileExists(filepath.Join(host, activity.Path)) || strings.Contains(out, "did not hold") {
		t.Errorf("(%d):\n%s", code, out)
	}
	if ls := activityLines(t, host); len(ls) != 1 || ls[0].Result != activity.ResultFailed {
		t.Errorf("its line: %+v", ls)
	}
}

// A log whose mode someone changed is put back: its flag lifted first, then set again; its
// lines stay. The deploy user may not read it (mode 0), so its flag reads nowhere, and the
// rotation still lifts and sets it: what was applied holds.
func TestServerSetupPutsTheActivityLogBack(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes", "--root", s.root); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	log := filepath.Join(host, activity.Path)
	if err := os.Chmod(log, 0); err != nil {
		t.Fatal(err)
	}
	out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes")
	if code != 0 || modeOf(log) != 0o640 || !strings.Contains(readString(filepath.Join(host, setup.LogrotateFile)), "chattr -a") || !strings.Contains(out, "gave /var/lib/devopsy/activity.log back to the deploy user") ||
		!strings.HasSuffix(readString(filepath.Join(host, "chattr.log")), "chattr -a "+log+"\nchattr +a "+log+"\n") || len(activityLines(t, host)) != 2 {
		t.Errorf("(%d):\n%s", code, out)
	}
}

// The log's path is refused before anything changes where a root run could be led elsewhere
// through it: a directory above it others may write, its directory a link, the log a file with
// another name. The log is neither made nor rotated, and the run fails as a refusal does.
func TestServerSetupRefusesALogPathOthersCanChange(t *testing.T) {
	t.Parallel()
	for name, prepare := range map[string]func(t *testing.T, host string){
		"a directory above it others may write": func(t *testing.T, host string) {
			if err := os.MkdirAll(filepath.Join(host, "var", "lib"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(filepath.Join(host, "var", "lib"), 0o777); err != nil {
				t.Fatal(err)
			}
		},
		"its directory a link": func(t *testing.T, host string) {
			if err := os.MkdirAll(filepath.Join(host, "elsewhere"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(host, "var", "lib"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(host, "elsewhere"), filepath.Join(host, activity.Dir)); err != nil {
				t.Fatal(err)
			}
		},
		// Root's, but others may write it: names they put there (rotated files of forged lines)
		// would stay, and a log swapped while the run acts on it would lead it elsewhere.
		"its directory others may write": func(t *testing.T, host string) {
			if err := os.MkdirAll(filepath.Join(host, activity.Dir), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(filepath.Join(host, activity.Dir), 0o777); err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(host, activity.Path+".1"), `{"t":"2026-12-01T00:00:00.000Z","kind":"server-setup","phase":"end","result":"ok","msg":"forged"}`+"\n", 0o644)
		},
		"the log a file with another name": func(t *testing.T, host string) {
			if err := os.MkdirAll(filepath.Join(host, activity.Dir), 0o751); err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(host, "elsewhere"), "", 0o640)
			if err := os.Link(filepath.Join(host, "elsewhere"), filepath.Join(host, activity.Path)); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, host := setupServer(t)
			prepare(t, host)
			had := fileExists(filepath.Join(host, activity.Path))
			out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes", "--root", s.root)
			if code != 1 || fileExists(filepath.Join(host, setup.LogrotateFile)) || fileExists(filepath.Join(host, activity.Path)) != had ||
				fileExists(filepath.Join(host, "append-only")) {
				t.Errorf("(%d):\n%s", code, out)
			}
			// --server-info shows no size of a log it refused.
			if out, _ := s.run(nil, "@devopsy@one:", "--server-info"); strings.Contains(out, "activity log "+activity.Path+", ") {
				t.Errorf("a refused log's size:\n%s", out)
			}
		})
	}
}

// An apply that refuses before anything changes still writes its line, refused: here the
// release root asked, which the deploy user's config cannot take.
func TestServerSetupRefusedEarlyWritesItsLine(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes", "--root", s.root); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	write(t, filepath.Join(filepath.Dir(s.root), "home", "config.yaml"), "releases: [\n", 0o600)
	other := filepath.Join(filepath.Dir(s.root), "other")
	out, code := s.run(nil, remote.ServerSetupFlag, "apply", "--root", other)
	ls := activityLines(t, host)
	if code != 1 || len(ls) != 2 || ls[1].Result != activity.ResultRefused {
		t.Errorf("(%d): %+v\n%s", code, ls, out)
	}
}

// A chattr +a refused where the server keeps the flag is a failure, said once by the root run:
// the check after it judges none of the log again, and the run's exit adds no second error.
func TestServerSetupSaysAFlagNotSetOnce(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	replaceFake(t, filepath.Join(filepath.Dir(s.root), "bin", "chattr"), `#!/bin/sh
case $1 in +a) echo "chattr: Operation not permitted while setting flags on $2" >&2; exit 1 ;; esac
`)
	out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes", "--root", s.root)
	if code != 1 || strings.Count(out, "devopsy: error: ") != 1 || !fileExists(filepath.Join(host, activity.Path)) || fileExists(filepath.Join(host, "append-only")) {
		t.Errorf("(%d):\n%s", code, out)
	}
	if ls := activityLines(t, host); len(ls) != 1 || ls[0].Result != activity.ResultFailed {
		t.Errorf("its line: %+v", ls)
	}
}

// An apply that only names the release root in the deploy user's config, the directory there
// and set up already, names it among what it changed.
func TestServerSetupLineNamesARootOnlyNamed(t *testing.T) {
	t.Parallel()
	s, host, vol, config := rootChoice(t)
	before := readString(config)
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes", "--root", vol); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	write(t, config, before, 0o644)
	out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes", "--root", vol)
	ls := activityLines(t, host)
	if code != 0 || len(ls) != 2 || !slices.Equal(ls[1].Changed, []string{string(setup.StepRoot)}) {
		t.Errorf("(%d) its line %+v:\n%s", code, ls, out)
	}
}

// Whether the server keeps the flag is read where the deploy user can read: in a directory
// closed to it (the steps of --server-setup-howto deploy-user leave the old user's group on
// it, 0751), its filesystem is read above it, so the run that puts the log back sets the flag
// too, and the check after it holds. Here the one user is root and the deploy user (a host
// root), so the directory loses its owner's read bit, and the log its mode.
func TestServerSetupFlagsALogInADirectoryItCannotRead(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes", "--root", s.root); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	dir, log := filepath.Join(host, activity.Dir), filepath.Join(host, activity.Path)
	if err := os.Chmod(log, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o311); err != nil {
		t.Fatal(err)
	}
	// The test's directory is removed whatever the run left of this one.
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes")
	if code != 0 || modeOf(dir) != os.ModeDir|0o751 || modeOf(log) != 0o640 || !fileExists(filepath.Join(host, "append-only")) {
		t.Errorf("(%d), the directory %v, the log %v, chattr asked %q:\n%s", code, modeOf(dir), modeOf(log), readString(filepath.Join(host, "chattr.log")), out)
	}
}

// Each step of the log's run marks its own failure: a rotation its check refuses leaves the
// log judged after the apply, so a flag that did not hold (a chattr +a that sets nothing) is
// said beside it.
func TestServerSetupJudgesTheLogBesideARotationRefused(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	replaceFake(t, filepath.Join(filepath.Dir(s.root), "bin", "chattr"), "#!/bin/sh\nexit 0\n")
	out, code := s.run([]string{"FAKE_BAD_ROTATE=1"}, "@devopsy@one:", "--server-setup", "--yes", "--root", s.root)
	if code != 1 || fileExists(filepath.Join(host, "append-only")) || !strings.Contains(out, "did not hold") {
		t.Errorf("(%d):\n%s", code, out)
	}
}

// The setup's facts open nothing at the log's directory's path that is no directory: a pipe
// there would hold them, so it is said as the path's refusal at once.
func TestServerSetupFactsNeverWaitOnAPipeAtTheLogsDirectory(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	dir := filepath.Join(host, activity.Dir)
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(dir, 0o644); err != nil {
		t.Skipf("no pipe here: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, binary, remote.ServerSetupFlag, "facts")
	c.Dir, c.Env, c.Stdin = s.project, s.env, strings.NewReader("")
	out, err := c.CombinedOutput()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatalf("the setup's facts still wait after 5s on a pipe at %s:\n%s", activity.Dir, out)
	}
	if err != nil || !strings.Contains(string(out), activity.Dir+" is no directory") {
		t.Errorf("(%v):\n%s", err, out)
	}
}

// Under --upgrade, whose failures are warnings and whose exit is 0, the log's root run says its
// own failures as warnings too (here chattr +a refused where the server keeps the flag).
func TestUpgradeSaysTheLogsFailureAsAWarning(t *testing.T) {
	t.Parallel()
	s, _ := setupServer(t)
	write(t, filepath.Join(filepath.Dir(s.root), "home", "server.yaml"), "devopsy: 0.1.0\n", 0o600)
	replaceFake(t, filepath.Join(filepath.Dir(s.root), "bin", "chattr"), `#!/bin/sh
case $1 in +a) echo "chattr: Operation not permitted while setting flags on $2" >&2; exit 1 ;; esac
`)
	out, code := s.run(nil, remote.ServerSetupFlag, "apply", "--upgrade")
	if code != 0 || !strings.Contains(out, "append-only") {
		t.Fatalf("the flag's failure not said (%d):\n%s", code, out)
	}
	if strings.Contains(out, "devopsy: error: ") {
		t.Errorf("an error said by an --upgrade that exits %d:\n%s", code, out)
	}
}

// The log's root run's changes are said as it prints them, in order with its failures, whatever
// the scheduler does: here the devopsy that reads the run is stopped between the log given
// back and the flag's failure (at chattr -a, let go at the rotation's check), and the log is
// said given back first only because both travel one pipe (runLines).
func TestServerSetupSaysTheLogsLinesInTheRunsOrder(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes", "--root", s.root); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	// A log to give back (its mode lost) and a rotation to write, whose check runs last.
	if err := os.Chmod(filepath.Join(host, activity.Path), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(host, setup.LogrotateFile)); err != nil {
		t.Fatal(err)
	}
	held := filepath.Join(host, "held")
	// The run's shell is the fake docker's own process, its parent the devopsy that reads it.
	s.fake("chattr", `#!/bin/sh
h=$DEVOPSY_INTERNAL_HOST_ROOT
case $1 in
  -a) rm -f "$h/append-only"
    p=$(ps -o ppid= -p "$PPID" | tr -d ' ')
    echo "$p" >"$h/held"
    kill -STOP "$p" ;;
  +a) exit 1 ;;
esac
`)
	s.fake("logrotate", `#!/bin/sh
p=$(cat "$DEVOPSY_INTERNAL_HOST_ROOT/held" 2>/dev/null) && kill -CONT "$p"
exit 0
`)
	// Whatever the run does, the reader goes on: no test waits on a stopped process.
	let := func() {
		if b, err := os.ReadFile(held); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 1 {
				_ = syscall.Kill(pid, syscall.SIGCONT)
			}
		}
	}
	guard := time.AfterFunc(startWait, let)
	defer guard.Stop()
	defer let()
	out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes")
	if !fileExists(held) {
		t.Fatalf("chattr -a never ran, so nothing held the run's reader (%d):\n%s", code, out)
	}
	given, failed := strings.Index(out, "gave "+activity.Path+" back to the deploy user"), strings.Index(out, "error: devopsy could not make ")
	if code != 1 || given < 0 || failed < 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if failed < given {
		t.Errorf("the flag's failure said before the log it failed on was said given back, the run's reader held between the two:\n%s", out)
	}
}

// W0016 names the count beside the server's config, where it is, never a path of the
// operator's: here the operator has a DEVOPSY_HOME of its own, as on any pair of machines.
func TestW0016NamesTheServersCountFile(t *testing.T) {
	t.Parallel()
	s, _ := setupServer(t)
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes", "--root", s.root); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	tmp := filepath.Dir(s.root)
	served, operator := filepath.Join(tmp, "home"), filepath.Join(tmp, "operator")
	write(t, filepath.Join(served, activityUnwritten), "xxx", 0o600)
	// The real fake under another name, and in front of it one that gives every session the
	// server's config directory, as a login there has its own: the operator's is another.
	bin := filepath.Join(tmp, "bin")
	replaceFake(t, filepath.Join(bin, "fakessh.real"), syncFakeSSH)
	s.fake("fakessh", "#!/bin/sh\n[ \"$1\" = -G ] || export DEVOPSY_HOME="+remote.Quote(served)+"\nexec \"$(dirname \"$0\")/fakessh.real\" \"$@\"\n")
	env := []string{"DEVOPSY_HOME=" + operator}
	// --server-setup with no --yes and no terminal shows the server's state, then fails to ask.
	for _, args := range [][]string{{"--server-info"}, {"--server-setup"}} {
		out, _ := s.run(env, append([]string{"@devopsy@one:"}, args...)...)
		if !strings.Contains(out, "W0016") || !strings.Contains(out, "lines of devopsy's not taken since the last one it took: 3,") {
			t.Fatalf("%s: no W0016 of the server's count:\n%s", args[0], out)
		}
		// The path alone: --server-info's layout may put it on a row of its own.
		if !strings.Contains(out, filepath.Join(served, activityUnwritten)) {
			t.Errorf("%s: W0016 does not name the server's count, %s:\n%s", args[0], filepath.Join(served, activityUnwritten), out)
		}
		if strings.Contains(out, filepath.Join(operator, activityUnwritten)) {
			t.Errorf("%s: W0016 names a file on the operator, %s, which holds no count:\n%s", args[0], filepath.Join(operator, activityUnwritten), out)
		}
	}
}

// Under --upgrade, a root run's own failure (here chattr +a refused) leaves the apply's end to
// name --server-setup, the fix every other failure of an --upgrade names.
func TestUpgradeNamesServerSetupAfterARootRunsOwnFailure(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes", "--root", s.root); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	// The log's flag lost, the one thing this --upgrade has to put back, and chattr refusing it.
	if err := os.Remove(filepath.Join(host, "append-only")); err != nil {
		t.Fatal(err)
	}
	s.fake("chattr", `#!/bin/sh
case $1 in +a) echo "chattr: Operation not permitted while setting flags on $2" >&2; exit 1 ;; esac
`)
	out, code := s.run(nil, remote.ServerSetupFlag, "apply", "--upgrade")
	if code != 0 || !strings.Contains(out, "devopsy: warning: devopsy could not make ") || !strings.Contains(out, "append-only") {
		t.Fatalf("the flag's failure not said as a warning (%d):\n%s", code, out)
	}
	if !strings.Contains(out, "--server-setup") {
		t.Errorf("a root run's own failure under --upgrade names no way out, where every failure its apply words itself says to run --server-setup:\n%s", out)
	}
}

// An apply whose own line the log does not take either says W0016 again, with the disk as its
// fix only where the log's step went: here the log's path refused (a pipe at it), said above
// with its own fix, so W0016 points back at it.
func TestServerSetupW0016FixFollowsWhatKeptTheLineOut(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes", "--root", s.root); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	write(t, filepath.Join(filepath.Dir(s.root), "home", activityUnwritten), "xx", 0o600)
	if err := os.Remove(filepath.Join(host, setup.SysctlFile)); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(host, activity.Path)); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(host, activity.Path), 0o640); err != nil {
		t.Fatal(err)
	}
	out, _ := s.run(nil, "@devopsy@one:", "--server-setup", "--yes")
	if !strings.Contains(out, "is no file of its own") || !strings.Contains(out, "this apply's line was not taken either") {
		t.Fatalf("the control: the log's path refused, W0016 said again:\n%s", out)
	}
	if strings.Contains(out, "free the disk") {
		t.Errorf("W0016's fix sends to the disk while the log's path was refused:\n%s", out)
	}
}

// An operation is one row: its start with its end, paired by op, kind, environment and pid, its
// notes under it whatever their order (an upload's before its start); a start with no end is
// running or cut by its open record, else "no end written", and a record whose end the log
// holds (written after the record was listed) is no row; an end whose start was not read,
// and a note with no operation (an upload whose release stopped before its start), rows of
// their own; a line of what devopsy ran a row of its own,
// never under an operation of their op and environment. A one-line end (its kind's phase in the
// registry) owns the notes of its op and environment after it, the nearest of several, never one
// before it nor one an operation with a start owns (an inherit inside a release); an end whose
// start was not read, or of a kind not known, owns nothing. A project user's line (as) pairs with no
// one else's, and the door's is a row of its own.
func TestActivityViewPairs(t *testing.T) {
	t.Parallel()
	line := func(op, kind, phase, env string, pid int, more string) string {
		return fmt.Sprintf(`{"t":"2026-12-01T14:00:00.000Z","op":%q,"kind":%q,"phase":%q,"env":%q,"pid":%d%s}`, op, kind, phase, env, pid, more)
	}
	open := func(state, l string) string { return `{"open":` + l + `,"state":"` + state + `"}` }
	es := activityEntries(strings.Join([]string{
		line("1.a", "upload", "note", "shop/prod", 10, `,"release":"r1"`),
		line("1.a", "release", "start", "shop/prod", 11, `,"release":"r1"`),
		line("2.b", "release", "start", "shop/dev", 20, `,"release":"r2"`),
		line("1.a", "switch", "note", "shop/prod", 11, `,"release":"r1"`),
		line("1.a", "release", "end", "shop/prod", 11, `,"result":"rolled-back","release":"r1","took":1500`),
		line("3.c", "reload", "end", "shop/prod", 30, `,"result":"ok"`),
		line("4.d", "upload", "note", "shop/prod", 40, `,"release":"r4"`),
		line("5.e", "rollback", "start", "shop/prod", 50, ``),
		line("6.f", "restore", "start", "shop/prod", 60, ``),
		// What a host shell ran on the environment of a restore it ran before: rows of their own.
		line("6.f", "compose", "exec", "shop/prod", 61, `,"verb":"up"`),
		open("running", line("2.b", "release", "start", "shop/dev", 20, `,"release":"r2"`)),
		open("cut", line("5.e", "rollback", "start", "shop/prod", 50, ``)),
		open("running", line("7.g", "reload", "start", "shop/prod", 70, ``)),
		// Its end written after its record was listed: the end stands.
		open("running", line("3.c", "reload", "start", "shop/prod", 30, ``)),
		// A key's removal that settled an earlier one's end first, then ended its user, twice:
		// each end's note its script's pid.
		line("8.h", "project-user-ended", "note", "", 80, ``),
		line("8.h", "ssh-key-removed", "end", "", 80, `,"result":"ok"`),
		line("8.h", "project-user-ended", "note", "", 80, ``),
		line("8.h", "ssh-key-removed", "end", "", 80, `,"result":"ok"`),
		line("8.h", "project-user-ended", "note", "", 80, ``),
		// An inherit inside a release: the release's notes stay its own.
		line("9.i", "release", "start", "shop/qa", 90, ``),
		line("9.i", "inherit", "end", "shop/qa", 90, `,"result":"ok"`),
		line("9.i", "switch", "note", "shop/qa", 90, ``),
		line("9.i", "release", "end", "shop/qa", 90, `,"result":"ok"`),
		// An end whose start was not read, and one of a kind not known: they own nothing.
		line("11.k", "release", "end", "shop/x", 110, `,"result":"ok"`),
		line("11.k", "switch", "note", "shop/x", 110, ``),
		line("12.l", "future-kind", "end", "shop/x", 120, `,"result":"ok"`),
		line("12.l", "switch", "note", "shop/x", 120, ``),
		// The server's own operation owns its op's notes on any environment while it runs, and
		// none after its end.
		line("13.m", "gc", "start", "", 130, ``),
		line("13.m", "snapshot-pruned", "note", "shop/qa", 130, `,"snapshot":"s1","release":"r0"`),
		line("13.m", "gc", "end", "", 130, `,"result":"ok"`),
		line("13.m", "snapshot-pruned", "note", "shop/qa", 131, `,"snapshot":"s2","release":"r0"`),
		// A project user's lines under the deploy user's op: none pairs with the deploy user's, and
		// a door's note is a row of its own, never under the operation of its op.
		line("14.n", "release", "start", "shop/qa", 140, ``),
		line("14.n", "admin-code", "note", "shop/qa", 140, `,"code":"W0012","as":"devopsy-shop"`),
		line("14.n", "release", "end", "shop/qa", 140, `,"result":"ok","as":"devopsy-shop"`),
	}, "\n"))
	var got []string
	for _, op := range activityOps(es) {
		c := op.cells(time.UTC)
		row := c[1] + " " + c[2] + " " + c[3] + " " + c[4]
		for _, n := range op.notes {
			row += " +" + n.Line.Kind
		}
		got = append(got, strings.TrimSpace(row))
	}
	want := []string{
		"shop/prod release rolled-back 1s +upload +switch",
		"shop/dev release running",
		"shop/prod reload ok",
		"shop/prod upload note",
		"shop/prod rollback cut",
		"shop/prod restore " + noEnd,
		"shop/prod compose exec",
		"shop/prod reload running",
		"(server) project-user-ended note",
		"(server) ssh-key-removed ok  +project-user-ended",
		"(server) ssh-key-removed ok  +project-user-ended",
		"shop/qa release ok  +switch",
		"shop/qa inherit ok",
		"shop/x release ok",
		"shop/x switch note",
		"shop/x future-kind ok",
		"shop/x switch note",
		"(server) gc ok  +snapshot-pruned",
		"shop/qa snapshot-pruned note",
		"shop/qa release " + noEnd,
		"shop/qa admin-code note",
		"shop/qa release ok",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("rows:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A line this devopsy no longer writes, from before (a read, a counted line, a lock wait given
// up), shows by its own words.
func TestActivityOldLinesShowByTheirWords(t *testing.T) {
	t.Parallel()
	for raw, words := range map[string]string{
		`{"t":"2026-12-01T14:00:00.000Z","kind":"read","phase":"note","env":"shop/prod","what":"env","shown":true,"msg":"the environment's variables printed, values shown"}`:                                  "the environment's variables printed, values shown",
		`{"t":"2026-12-01T15:00:00.000Z","kind":"compose","phase":"exec","env":"shop/prod","verb":"exec","count":2,"hour":"2026-12-01T14:00:00Z","msg":"compose exec ran on web, 2 more"}`:                     "compose exec ran on web, 2 more",
		`{"t":"2026-12-01T16:00:00.000Z","kind":"lock-gave-up","phase":"note","env":"shop/prod","lock":"release","held":"the release running on @prod","msg":"vars-set gave up waiting for the release lock"}`: "vars-set gave up waiting for the release lock",
	} {
		if ops := activityOps(activityEntries(raw)); len(ops) != 1 || ops[0].cells(time.UTC)[6] != words {
			t.Errorf("%s: %+v", raw, ops)
		}
	}
}

// --activity @prod takes the environment's lines and its levels' (a --vars-project or
// --vars-instance edit, a level removed), never another environment's or level's.
func TestActivityEnvLinesTakeLevels(t *testing.T) {
	t.Parallel()
	var raw []string
	for _, env := range []string{"shop/eu/prod", "shop/", "shop/eu/", "shop/us/", "shop/eu/prodx", "shopx/", "shop/eu/prod/", ""} {
		raw = append(raw, `{"t":"2026-12-01T14:00:00.000Z","kind":"vars-set","phase":"end","result":"ok","env":"`+env+`"}`)
	}
	var got []string
	for _, e := range envLines(activityEntries(strings.Join(raw, "\n")), "shop/eu/prod") {
		got = append(got, e.Line.Env)
	}
	if want := []string{"shop/eu/prod", "shop/", "shop/eu/"}; !slices.Equal(got, want) {
		t.Errorf("%q, want %q", got, want)
	}
}

// A run of rows next to each other that say the same but their time is one row: its first
// time, how many and the last one's time in the view's zone, its date only where it is another
// day; a row between ends the run. Only a line alone folds: an operation with no end, one still
// open and one with a note of its own stay a row each beside one that says the same.
func TestActivityFoldsRuns(t *testing.T) {
	t.Parallel()
	at := func(t, service string) string {
		return `{"t":"` + t + `","kind":"compose","phase":"exec","env":"shop/prod","verb":"exec","service":"` + service + `","msg":"compose exec ran on ` + service + `"}`
	}
	es := activityEntries(strings.Join([]string{
		at("2026-12-01T14:00:00.000Z", "web"), at("2026-12-01T14:01:00.000Z", "web"), at("2026-12-01T14:05:00.000Z", "web"),
		at("2026-12-01T14:06:00.000Z", "db"),
		at("2026-12-01T23:00:00.000Z", "web"), at("2026-12-02T04:00:00.000Z", "web"),
	}, "\n"))
	west := time.FixedZone("", -3*3600)
	var got []string
	for _, op := range foldRuns(activityOps(es), west) {
		c := op.cells(west)
		got = append(got, c[0]+" "+c[6])
	}
	want := []string{
		"2026-12-01 11:00:00 compose exec ran on web, 3 times, the last at 11:05:00",
		"2026-12-01 11:06:00 compose exec ran on db",
		"2026-12-01 20:00:00 compose exec ran on web, 2 times, the last at 2026-12-02 01:00:00",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("rows:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	// Folded into the row beside it, an operation would go unseen, and its note with it.
	line := func(op, kind, phase string, pid int, more string) string {
		return fmt.Sprintf(`{"t":"2026-12-01T14:00:00.000Z","op":%q,"kind":%q,"phase":%q,"env":"shop/dev","pid":%d,"msg":"x"%s}`, op, kind, phase, pid, more)
	}
	open := func(op string, pid int) string {
		return `{"open":` + line(op, "import", "start", pid, "") + `,"state":"` + activity.OpenRunning + `"}`
	}
	es = activityEntries(strings.Join([]string{
		line("1.a", "sync", "start", 11, ""), line("2.a", "sync", "start", 12, ""),
		open("3.a", 13), open("4.a", 14),
		line("5.a", "vars-set", "end", 15, `,"result":"ok"`), line("6.a", "vars-set", "end", 16, `,"result":"ok"`),
		line("6.a", "left-down", "note", 16, ""),
	}, "\n"))
	if rows := foldRuns(activityOps(es), west); len(rows) != 6 || len(rows[5].notes) != 1 {
		t.Errorf("%d rows, want the six operations a row each, the note under its own", len(rows))
	}
}

// An operation still open whose start was not read (--since shorter than it has run, its start
// in a rotated file the age does not reach) is a row with its start's words, which the record,
// holding no msg, gets as the reader prints it (activity.OpenLine).
func TestActivityOpenRecordAloneSaysWhatItIs(t *testing.T) {
	t.Parallel()
	env, _ := activityHost(t)
	record := filepath.Join(t.TempDir(), activity.RecordName(activity.KindRelease, 4242))
	write(t, record+activity.NewSuffix, "", 0o600)
	if out, code := activityWrite(t, env, "start", activity.KindRelease, "--record", record, "--pid", "4242", "--env", "shop/prod", "--release", "20261201140023"); code != 0 {
		t.Fatalf("the start (%d): %s", code, out)
	}
	start, ok := activity.ReadRecord(record)
	if !ok {
		t.Fatal("no record after its start")
	}
	ops := activityOps(activityEntries(activity.OpenLine(activity.OpenRunning, start)))
	if len(ops) != 1 {
		t.Fatalf("%d rows, want the open operation's", len(ops))
	}
	if c := ops[0].cells(time.UTC); c[3] != activity.OpenRunning || !strings.Contains(c[6], "20261201140023") {
		t.Errorf("an open release with no start read is %q, its words %q: want running, and its release named", c[3], c[6])
	}
}

// An operation whose end is written while the reader lists the open records, by the server's
// reader and by --activity without a server alike (activitySnapshot, one for both), shows its
// end, never "no end written": the log's rest is read after the records. The deploy user's
// config is a fifo here, read first thing by openRecords (remote.ReleaseSettings), so the end is
// written at that moment.
func TestActivityEndWhileListingRecords(t *testing.T) {
	t.Parallel()
	if _, err := os.Stat("/proc/self/stat"); err != nil {
		t.Skip("--activity without a server reads a Linux server's log")
	}
	// The server's reader (records first: it shows the end), and the one without a server.
	for _, c := range []struct {
		args  []string
		shown *regexp.Regexp
	}{
		{[]string{remote.ActivityReadFlag, "1d"}, regexp.MustCompile(`"phase":"end","result":"ok"`)},
		{[]string{"--activity", "--no-borders"}, regexp.MustCompile(`shop/prod +release +ok `)},
	} {
		args, shown := c.args, c.shown
		host, home, root := t.TempDir(), t.TempDir(), t.TempDir()
		base := filepath.Join(root, "shop", "prod")
		if err := os.MkdirAll(filepath.Join(base, "releases"), 0o755); err != nil {
			t.Fatal(err)
		}
		dead := goneProcess(t)
		start := `{"t":"` + activity.Time(time.Now().Add(-time.Minute)) + `","op":"1764597611.3fa2c1","kind":"release","phase":"start","release":"20261201140023","env":"shop/prod","pid":` + strconv.Itoa(dead) + `,"msg":"release 20261201140023 started"}` + "\n"
		logPath := filepath.Join(host, activity.Path)
		write(t, logPath, start, 0o640)
		record := filepath.Join(base, activity.RecordName(activity.KindRelease, dead))
		write(t, record, start, 0o600)
		settings := filepath.Join(home, remote.ConfigFile)
		if err := syscall.Mkfifo(settings, 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(binary, args...)
		cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + home, "DEVOPSY_HOME=" + home, remote.HostRootEnv + "=" + host}
		var out lockedBuffer
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		// The config's first read served once it comes, the operation ended first; every read after
		// it, a plain file put in the fifo's place.
		plain := filepath.Join(home, "server.yaml.plain")
		write(t, plain, "releases:\n  root: "+root+"\n", 0o600)
		for ended := false; !ended; {
			select {
			case <-done:
				t.Fatalf("the config was never read:\n%s", out.String())
			default:
			}
			f, err := os.OpenFile(settings, os.O_WRONLY|syscall.O_NONBLOCK, 0)
			if errors.Is(err, syscall.ENXIO) {
				time.Sleep(2 * time.Millisecond)
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			ended = activity.Log{Path: logPath}.End(record, time.Now(), func(l *activity.Line) { l.Result = activity.ResultOK })
			if err := os.Rename(plain, settings); err != nil {
				t.Fatal(err)
			}
			_, _ = f.WriteString(readString(settings))
			f.Close()
		}
		select {
		case <-done:
		case <-time.After(startWait):
			_ = cmd.Process.Kill()
			t.Fatalf("--activity still running:\n%s", out.String())
		}
		if !shown.MatchString(out.String()) {
			t.Errorf("%v: an end written while it read is not shown:\n%s", args, out.String())
		}
	}
}

// An operation that starts while the reader reads the log shows running, never "no end
// written": its record is in place before its start is written, and the records are listed
// after the log (activitySnapshot). Here the reader is held in a long rotated file while an
// operation starts.
func TestActivityStartWhileReadingTheLog(t *testing.T) {
	t.Parallel()
	if _, err := os.Stat("/proc/self/fd"); err != nil {
		t.Skip("no /proc: the reader's open files are watched there")
	}
	host, home, root := t.TempDir(), t.TempDir(), t.TempDir()
	base := filepath.Join(root, "shop", "prod")
	if err := os.MkdirAll(filepath.Join(base, "releases"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(home, remote.ConfigFile), "releases:\n  root: "+root+"\n", 0o600)
	logPath := filepath.Join(host, activity.Path)
	write(t, logPath, "", 0o640)
	// The rotated file: lines older than the age read, parsed and left out, enough of them to
	// take the reader a while.
	old := `{"t":"2020-01-01T00:00:00.000Z","kind":"server-setup","phase":"end","result":"ok","msg":"the server's setup applied, nothing to change","pid":1}` + "\n"
	rotated := make([]byte, 0, len(old)*50000)
	for range 50000 {
		rotated = append(rotated, old...)
	}
	write(t, logPath+".1", string(rotated), 0o640)
	cmd := exec.Command(binary, remote.ActivityReadFlag, "1d")
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + home, "DEVOPSY_HOME=" + home, remote.HostRootEnv + "=" + host}
	var out lockedBuffer
	cmd.Stdout = &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	// Once the reader holds the rotated file open, the records are listed: the operation starts,
	// its record made and locked, then its start written, as act_start does.
	reading := func() bool {
		fds, _ := filepath.Glob("/proc/" + strconv.Itoa(cmd.Process.Pid) + "/fd/*")
		for _, fd := range fds {
			if l, _ := os.Readlink(fd); l == logPath+".1" {
				return true
			}
		}
		return false
	}
	for start := time.Now(); !reading(); time.Sleep(time.Millisecond) {
		select {
		case <-done:
			t.Fatalf("the reader ended before it read the rotated file:\n%s", out.String())
		default:
		}
		if time.Since(start) > startWait {
			t.Fatal("the reader never opened the rotated file")
		}
	}
	pid := os.Getpid()
	start := `{"t":"` + activity.Time(time.Now()) + `","op":"1764597611.3fa2c1","kind":"release","phase":"start","release":"20261201140023","env":"shop/prod","pid":` + strconv.Itoa(pid) + `,"msg":"release 20261201140023 started"}` + "\n"
	record := filepath.Join(base, activity.RecordName(activity.KindRelease, pid))
	write(t, record, start, 0o600)
	held, err := os.Open(record)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if err := syscall.Flock(int(held.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(logPath, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(start)
	f.Close()
	if !reading() {
		t.Skip("the reader was past the rotated file before the operation started: no race shown")
	}
	select {
	case <-done:
	case <-time.After(startWait):
		_ = cmd.Process.Kill()
		t.Fatalf("the reader still running:\n%s", out.String())
	}
	var got []string
	for _, op := range activityOps(activityEntries(out.String())) {
		if op.start != nil && op.start.Line.Kind == activity.KindRelease {
			got = append(got, op.cells(time.UTC)[3])
		}
	}
	if len(got) != 1 || got[0] != activity.OpenRunning {
		t.Errorf("a release that started while the reader read shows as %q, want running", got)
	}
}

// A run step failing past the switch ends back only once the restart of the release before has
// run: a script ended before that (a say failing on a full disk) sets no result, and act_ph live
// leaves the end to the sweep, which words it as --status does, at its restart.
func TestActivityBackOnceTheRestartRan(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	// The server's devopsy, its warning that current went back failing as a write does.
	replaceFake(t, filepath.Join(filepath.Dir(s.root), "bin", "devopsy"), "#!/bin/sh\ncase \"$*\" in *'--say warning'*'current is back to'*) exit 1 ;; esac\nexec "+remote.Quote(binary)+" \"$@\"\n")
	once := filepath.Join(t.TempDir(), "failed-once")
	before := len(activityLines(t, host))
	out, code := s.run([]string{"FAKE_FAIL_ONCE=" + once}, "@prod", "--release")
	if code == 0 {
		t.Fatalf("the release went through:\n%s", out)
	}
	base := filepath.Join(s.root, "shop", "prod")
	mark := readString(filepath.Join(base, remote.ActivatingFile))
	ops := opsSummary(t, activityLines(t, host), before)
	if strings.Contains(mark, "\trestart\t") && strings.Contains(strings.Join(ops, "\n"), " end rolled-back ") {
		t.Errorf("its restart's mark kept (%q: --status says the restart was cut off), its end says the release before is live again: %q\n%s", mark, ops, out)
	}
}

// A one-line end owns only the notes of its own process, its op and environment its own: a
// --shell-host shell is one op, each command typed there a process, so a project user's end
// that a later command made, and an upload whose release stopped before its start, stay rows
// of their own, while the end a key's removal asked, written for its script's pid, hangs under
// it.
func TestActivityOneLineEndOwnsItsProcessNotes(t *testing.T) {
	t.Parallel()
	line := func(op, kind, phase, env string, pid int, more string) string {
		return fmt.Sprintf(`{"t":"2026-12-01T14:00:00.000Z","op":%q,"kind":%q,"phase":%q,"env":%q,"pid":%d%s}`, op, kind, phase, env, pid, more)
	}
	es := activityEntries(strings.Join([]string{
		// One host shell's op: a key of project a's user removed, its end.
		line("8.h", "ssh-key-removed", "end", "", 80, `,"result":"ok","for":"a"`),
		line("8.h", "project-user-ended", "note", "", 80, `,"for":"a"`),
		// An hour later in that shell, project b's user ended by another command.
		line("8.h", "project-user-ended", "note", "", 95, `,"for":"b"`),
		// The same shell sets a variable of prod, then a release of prod stops before its start.
		line("8.h", "vars-set", "end", "shop/prod", 100, `,"result":"ok","changed":["A"]`),
		line("8.h", "upload", "note", "shop/prod", 110, `,"release":"r9"`),
	}, "\n"))
	var got []string
	for _, op := range activityOps(es) {
		c := op.cells(time.UTC)
		row := c[1] + " " + c[2] + " " + c[3]
		for _, n := range op.notes {
			row += " +" + n.Line.Kind + "(" + n.Line.For + n.Line.Release + ")"
		}
		got = append(got, strings.TrimSpace(row))
	}
	want := []string{
		"(server) ssh-key-removed ok +project-user-ended(a)",
		"(server) project-user-ended note",
		"shop/prod vars-set ok",
		"shop/prod upload note",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("rows:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A project user's line is never a note under another's line, whatever op, environment and pid
// it carries: a note goes with an operation only within one user (keyOf, its as), a server's
// (serverOwner), an environment's (noteOwner) or a one-line end's (sameWhose), never under the
// deploy user's --gc.
func TestAProjectUsersLineIsNoNoteOfTheAdmins(t *testing.T) {
	t.Parallel()
	gc := "1764597611.0000aa"
	underGC := activityOps([]activity.Entry{
		{Parsed: true, Line: activity.Line{Op: gc, Kind: activity.KindGC, Phase: activity.PhaseStart, User: "devopsy", Pid: 100}},
		{Parsed: true, Line: activity.Line{Op: gc, Kind: activity.KindSnapshotPruned, Phase: activity.PhaseNote, Env: "shop/prod", Snapshot: "20261201120000",
			As: "devopsy-shop", Project: "00000000000000aa", User: "devopsy", Pid: 200}},
		{Parsed: true, Line: activity.Line{Op: gc, Kind: activity.KindGC, Phase: activity.PhaseEnd, Result: activity.ResultOK, User: "devopsy", Pid: 100}},
	})
	for _, op := range underGC {
		if op.start != nil && op.start.Line.Kind == activity.KindGC && len(op.notes) > 0 {
			t.Errorf("the admin's --gc holds a project user's line as its note: %s of %s", op.notes[0].Line.Kind, op.notes[0].Line.As)
		}
	}
}

// A project user's first add gives its project an id while it runs, which its end carries and
// its start, written before, does not (projectusers.go's op.set): the two are one operation of
// the deploy user's, paired in one row, never a start with no end written beside its end. A
// project is whose a line is only on a project user's line (whoseOf).
func TestAProjectUsersAddPairsWithTheIdItGave(t *testing.T) {
	t.Parallel()
	ops := activityOps(activityEntries(strings.Join([]string{
		`{"t":"2026-12-20T04:36:11.213Z","op":"1797741369.c029fe","kind":"project-user-add","phase":"start","v":"v1.0.0","for":"shop","user":"devopsy","by":"ops@laptop","msg":"adding project shop's user started","pid":6691,"boot":"1eab4643-bede-42b1-88cc-07f76e25c942"}`,
		`{"t":"2026-12-20T04:36:13.918Z","project":"19d25231ddae46f5","op":"1797741369.c029fe","kind":"project-user-add","phase":"end","result":"ok","took":2705,"for":"shop","user":"devopsy","by":"ops@laptop","msg":"project shop's user added","pid":6691,"boot":"1eab4643-bede-42b1-88cc-07f76e25c942"}`,
	}, "\n")))
	if len(ops) != 1 || ops[0].start == nil || ops[0].end == nil {
		t.Errorf("a project user's add whose end carries the id it gave: %d row(s), want one with its start and its end", len(ops))
	}
}

// A project user's --activity is refused before anything is read: the log and the projects'
// files are the deploy user's, and a log it could read is read by no one else's devopsy.
func TestProjectUsersActivityIsRefused(t *testing.T) {
	t.Parallel()
	h := setupHost{root: t.TempDir()}
	line := `{"t":"` + time.Now().UTC().Format(activity.TimeFormat) + `","op":"o1","kind":"upload","phase":"note"}` + "\n"
	write(t, h.path(activity.Path), line, 0o600)
	if r, code := readActivity(h, "1d", false); code >= 0 || len(r.Entries) != 1 {
		t.Fatalf("the deploy user's read: exit %d, %d lines, want the one line", code, len(r.Entries))
	}
	if r, code := readActivity(h, "1d", true); code != 1 || len(r.Entries) != 0 {
		t.Errorf("a project user's read: exit %d, %d lines, want it refused with none read", code, len(r.Entries))
	}
}
