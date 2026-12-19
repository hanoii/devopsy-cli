package remote

import (
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// What --project-users setup runs as root on the host for the door's pieces is POSIX sh, and
// what it writes names the deploy user and the devopsy it found: the groups, the door's two sudo
// rules, the script sshd runs, sshd's block for the project users' group alone, and the
// door's docker and login shell, devopsy itself. Each check comes before what it protects: who
// is in the group and a real docker before anything lands, each piece's own check inside put,
// and sshd's of the whole config before the drop-in stays and before sshd is reloaded.
func TestDoorPiecesScript(t *testing.T) {
	t.Parallel()
	s := DoorPiecesScript("deploy", "/opt/bin/devopsy")
	if out, err := exec.Command("sh", "-n", "-c", s).CombinedOutput(); err != nil {
		t.Fatalf("sh -n: %v\n%s", err, out)
	}
	if strings.Contains(s, "restart_flag") || strings.Contains(s, RebootRequired) {
		t.Error("the pieces' run asks for a reboot, which a reload makes needless")
	}
	for _, want := range []string{
		"Cmnd_Alias DEVOPSY_DOOR = /opt/bin/devopsy --door *",
		// The session's hints alone come through the door's sudo, by name, and no pty of
		// sudo's own between the caller's terminal and the door: under sudo-rs's, a compose
		// exec's plugin stopped at its start, and nothing resumed it.
		`Defaults!DEVOPSY_DOOR env_reset, !env_keep, env_keep = "DEVOPSY_INTERNAL_ADDRESS DEVOPSY_INTERNAL_HINT_ADDRESS DEVOPSY_INTERNAL_PROOF DEVOPSY_INTERNAL_OP", !setenv, !use_pty`,
		"%devopsy-projects ALL=(deploy : devopsy-door) NOPASSWD: DEVOPSY_DOOR",
		"Cmnd_Alias DEVOPSY_DOOR_READ = /opt/bin/devopsy --door-read *",
		"Defaults!DEVOPSY_DOOR_READ env_reset, !env_keep, !setenv",
		"deploy ALL=(%devopsy-projects) NOPASSWD: DEVOPSY_DOOR_READ",
		"--authorized-keys",
		"Match Group devopsy-projects",
		"AuthorizedKeysFile none",
		"AuthorizedKeysCommandUser deploy",
		"visudo -cqf",
		"sshd -t",
		"for g in devopsy-projects devopsy-door; do",
		// A groupadd that fails ends the run: alone on its line, never in an and-or list,
		// where set -e lets it go.
		"\n  groupadd --system \"$g\"\n",
		// The door's entrance for a project user, never over a real docker.
		"piece_link '/opt/bin/devopsy' /usr/local/bin/docker",
		"/usr/local/bin/docker is a real docker",
		// sshd reads the drop-in at a reload by its service, never at a reboot asked.
		`sd reload "$unit"`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("no %q", want)
		}
	}
	last := -1
	for _, step := range []string{
		// sshd checks devopsy's drop-in, on a copy of its config, before anything is written.
		"sshd would ignore its own keys", "is a real docker", "&& dt=0 || dt=$?", "groupadd --system",
		"piece /etc/sudoers.d/devopsy-projects 440 'visudo -cqf \"$1\"'", "piece /usr/local/libexec/devopsy-authorized-keys 755 'sh -n \"$1\"'",
		"if piece /etc/ssh/sshd_config.d/devopsy.conf 644 'true'",
		// sshd checks its config right before each reload, a drop-in unchanged included.
		`elif ! sshd_check; then`, `sd reload "$unit"`,
	} {
		i := strings.Index(s, step)
		if i < last {
			t.Errorf("%q comes too early, or is not there (%d, after %d)", step, i, last)
		}
		last = max(last, i)
	}
}

// What --project-users add runs as root on the host is POSIX sh, and makes the user alone, the
// door's pieces being --project-users setup's: its user and group by the id given, no
// subordinate ids, no cron or at job, no user manager, devopsy as its login shell, sshd's
// reading of the user checked, and its own config written as that user. Each check comes
// before what it protects: whose the user and the tree are before anything lands, sshd's
// reading of the user before its cron ban and its home, and the user's config written as that
// user, only for one made here.
func TestDoorHostScript(t *testing.T) {
	t.Parallel()
	s := DoorHostScript("deploy")
	if out, err := exec.Command("sh", "-n", "-c", s).CombinedOutput(); err != nil {
		t.Fatalf("sh -n: %v\n%s", err, out)
	}
	for _, want := range []string{
		"sshd_dump -C",
		"for f in /etc/cron.deny /etc/at.deny; do",
		`rm -f "/var/lib/systemd/linger/$user"`,
		// No user manager, and a login shell that reads nothing of the home.
		`ln -sfn /dev/null "/etc/systemd/system/user@$uid.service"`,
		"--shell " + DoorShell + " ",
		"usermod -s " + DoorShell + ` "$user"`,
		// No subordinate ids, for a user made here or one that was there; its uid and its
		// group's gid the one id the deploy user gave it, never one useradd picks.
		`groupadd -g "$id" "$user"`,
		`useradd -K SUB_UID_COUNT=0 -K SUB_GID_COUNT=0 -u "$id" -g "$id" `,
		"for f in /etc/subuid /etc/subgid; do",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("no %q", want)
		}
	}
	if strings.Contains(s, "piece") || strings.Contains(s, DoorSudoers) || strings.Contains(s, "groupadd --system") {
		t.Error("add writes the door's pieces, setup's")
	}
	last := -1
	for _, step := range []string{
		"is there already, and no project user", "is there already, and not $1's",
		"no id given for $user", "groupadd -g", "useradd ", "sshd_dump -C", "/etc/cron.deny",
		`if [ -n "$made" ] && [ -n "$root" ]; then`, `runuser -u "$user" -- sh -c`,
	} {
		i := strings.Index(s, step)
		if i < last {
			t.Errorf("%q comes too early, or is not there (%d, after %d)", step, i, last)
		}
		last = max(last, i)
	}
}

// A door piece setup writes, a file or a link, under the host root, is said on stdout as put
// with its path as the host names it, for setup to say and judge; one it leaves as it is says
// nothing.
func TestDoorPieceSaysWhatItPut(t *testing.T) {
	t.Parallel()
	host := t.TempDir()
	run := func(call string, args ...string) string {
		t.Helper()
		out, err := exec.Command("sh", append([]string{"-c", "set -eu\nhost_root=" + host + "\n" + hostPut + doorPieceSh + call, "sh"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v\n%s", call, err, out)
		}
		return string(out)
	}
	file := `piece "$1" 640 true "$2" || :`
	link := `piece_link "$1" "$2"`
	for _, c := range []struct {
		what, call string
		args       []string
		want       string
	}{
		{"a file made", file, []string{"/rule", "one\n"}, SetupPut + " /rule\n"},
		{"a file the same", file, []string{"/rule", "one\n"}, ""},
		{"a file written again", file, []string{"/rule", "two\n"}, SetupPut + " /rule\n"},
		{"a link made", link, []string{"/opt/a", "/link"}, SetupPut + " /link\n"},
		{"a link the same", link, []string{"/opt/a", "/link"}, ""},
		{"a link to another", link, []string{"/opt/b", "/link"}, SetupPut + " /link\n"},
	} {
		if got := run(c.call, c.args...); got != c.want {
			t.Errorf("%s: said %q, want %q", c.what, got, c.want)
		}
	}
	if data, _ := os.ReadFile(filepath.Join(host, "rule")); string(data) != "two\n" {
		t.Errorf("the file holds %q", data)
	}
	if target, _ := os.Readlink(filepath.Join(host, "link")); target != "/opt/b" {
		t.Errorf("the link names %q", target)
	}
}

// The root read of the door's pieces (--project-users setup's, add's, --server-info's), under
// the host root, tells each one the host has otherwise than this devopsy writes it, a missing
// one said so, and none that is the same, a file's text through a link (put leaves a link with
// the same text) as well, and a group by the group file; and whether the live sshd read the
// door's drop-in, by its pid file.
func TestDoorPiecesStale(t *testing.T) {
	t.Parallel()
	host := t.TempDir()
	at := func(name string) string { return filepath.Join(host, name) }
	pieces := []DoorPiece{
		{Group: "devopsy-projects"},
		{Group: "devopsy-door"},
		{Path: "/same", Text: "rule\n", Mode: "600"},
		{Path: "/other", Text: "rule\n", Mode: "600"},
		{Path: "/missing", Text: "rule\n", Mode: "600"},
		{Path: "/through-link", Text: "rule\n", Mode: "600"},
		{Path: "/mode", Text: "rule\n", Mode: "440"},
		{Path: "/link-same", Link: "/opt/devopsy"},
		{Path: "/link-other", Link: "/opt/devopsy"},
		{Path: "/link-missing", Link: "/opt/devopsy"},
		{Path: "/link-a-file", Link: "/opt/devopsy"},
	}
	if err := os.Mkdir(at("etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"same": "rule\n", "mode": "rule\n", "other": "old rule\n", "real": "rule\n", "link-a-file": "x", "etc/group": "devopsy-projects:x:990:\n"} {
		if err := os.WriteFile(at(name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{"through-link": at("real"), "link-same": "/opt/devopsy", "link-other": "/usr/bin/devopsy"} {
		if err := os.Symlink(target, at(link)); err != nil {
			t.Fatal(err)
		}
	}
	out, err := exec.Command("sh", append([]string{"-c", DoorPiecesRead, "sh"}, DoorPiecesArgs(host, true, pieces)...)...).Output()
	if err != nil {
		t.Fatalf("the read: %v", err)
	}
	stale, err := DoorPiecesStale(pieces, string(out))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, p := range stale.Stale {
		got = append(got, fmt.Sprintf("%s %v", p.Name(), p.Missing))
	}
	want := []string{"the group devopsy-door true", "/other false", "/missing true", "/mode false", "/link-other false", "/link-missing true", "/link-a-file false"}
	if !slices.Equal(got, want) {
		t.Errorf("stale %v, want %v", got, want)
	}
	if stale.SSHDBehind || stale.SSHDListens {
		t.Errorf("no sshd listening: %+v", stale)
	}
	// An sshd whose pid file is older than the drop-in has not read it.
	bin := filepath.Join(host, "bin")
	write(t, filepath.Join(bin, "sshd"), "#!/bin/sh\necho 'pidfile /run/sshd.pid'\n")
	if err := os.Chmod(filepath.Join(bin, "sshd"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, at("run/sshd.pid"), "4242\n")
	if err := os.MkdirAll(at("proc/4242"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, at(DoorSSHDropIn), "Match Group devopsy-projects\n")
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(at("run/sshd.pid"), old, old); err != nil {
		t.Fatal(err)
	}
	c := exec.Command("sh", append([]string{"-c", DoorPiecesRead, "sh"}, DoorPiecesArgs(host, true, pieces)...)...)
	c.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
	if out, err := c.Output(); err != nil {
		t.Fatalf("the read: %v", err)
	} else if got, err := DoorPiecesStale(pieces, string(out)); err != nil || !got.SSHDBehind || !got.SSHDListens {
		t.Errorf("an sshd started before the drop-in: %+v %v", got, err)
	}
	// A pid file whose pid runs no more is no listening sshd.
	if err := os.Remove(at("proc/4242")); err != nil {
		t.Fatal(err)
	}
	c = exec.Command("sh", append([]string{"-c", DoorPiecesRead, "sh"}, DoorPiecesArgs(host, true, pieces)...)...)
	c.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
	if out, err := c.Output(); err != nil {
		t.Fatalf("the read: %v", err)
	} else if got, err := DoorPiecesStale(pieces, string(out)); err != nil || got.SSHDBehind || got.SSHDListens || got.SSHDRefuses != "" {
		t.Errorf("a pid file left by an sshd gone: %+v %v", got, err)
	}
	// A read cut short is no judgment.
	if _, err := DoorPiecesStale(pieces, "none\n"); err == nil {
		t.Error("a read of one line for ten pieces passed")
	}
}

// A config sshd refuses reads as what sshd said, never as no sshd listening, whatever the times
// of its pid file and the drop-in: its lines joined, without the carriage return OpenSSH ends
// each stderr line with, a notice of an option it takes kept before what it refuses, and an
// sshd -T that fails saying nothing still a refusal, since its exit says it failed. No one
// line is its refusal by its place: notices may come first (the five options OpenSSH dropped in
// 7.4 and 7.5, still in an sshd_config kept through upgrades, each noted on every run), a count
// of what it refused last, and the refusal between them is kept.
func TestDoorPiecesReadSaysSSHDsRefusal(t *testing.T) {
	t.Parallel()
	const notice = `/etc/ssh/sshd_config line 5: Deprecated option UsePrivilegeSeparation`
	const refusal = DoorSSHDropIn + ` line 9: unsupported option "maybe".`
	type sshdSays struct {
		sshd string
		want string // "" for anything sshd's failure reads as, so long as it is a refusal
		has  string // a line of it the read keeps, wherever among the others
	}
	cases := map[string]sshdSays{
		"its lines joined": {sshd: `printf '/etc/ssh/sshd_config.d/x.conf: line 1: Bad configuration option: Bogus\r\n/etc/ssh/sshd_config.d/x.conf: terminating, 1 bad configuration options\r\n' >&2; exit 255`,
			want: "/etc/ssh/sshd_config.d/x.conf: line 1: Bad configuration option: Bogus; /etc/ssh/sshd_config.d/x.conf: terminating, 1 bad configuration options"},
		"a refusal alone":           {sshd: `echo '` + refusal + `' >&2; exit 255`, want: refusal},
		"a notice before a refusal": {sshd: `echo '` + notice + `' >&2; echo '` + refusal + `' >&2; exit 255`, want: notice + "; " + refusal},
		"a failure with no words":   {sshd: `exit 255`},
	}
	// As OpenSSH 10.0 says them, checked on Debian 13: the notices on parsing, then each bad
	// option and their count.
	notices := []string{
		"/etc/ssh/sshd_config line 16: Deprecated option KeyRegenerationInterval",
		"/etc/ssh/sshd_config line 17: Deprecated option ServerKeyBits",
		"/etc/ssh/sshd_config line 31: Deprecated option RSAAuthentication",
		"/etc/ssh/sshd_config line 38: Deprecated option RhostsRSAAuthentication",
		"/etc/ssh/sshd_config line 62: Deprecated option UsePrivilegeSeparation",
	}
	const last = "/etc/ssh/sshd_config: line 90: Bad configuration option: Bogus"
	for _, n := range []int{4, 5} {
		said := strings.Join(append(append([]string{}, notices[:n]...), last, "/etc/ssh/sshd_config: terminating, 1 bad configuration options"), `\r\n`)
		cases[fmt.Sprintf("%d notices before a refusal", n)] = sshdSays{sshd: `printf '` + said + `\r\n' >&2; exit 255`, has: last}
	}
	for name, c := range cases {
		// An sshd that listens, its pid file older than the drop-in.
		host, bin := sshdHost(t, c.sshd, time.Now().Add(-time.Hour))
		write(t, filepath.Join(host, DoorSSHDropIn), doorDropIn("deploy"))
		got := sshdRead(t, host, bin)
		if got.SSHDListens || got.SSHDBehind || got.SSHDRefuses == "" || c.want != "" && got.SSHDRefuses != c.want || !strings.Contains(got.SSHDRefuses, c.has) {
			t.Errorf("%s: a config sshd refuses reads as %+v, want what it said, its lines joined, %q, holding %q", name, got, c.want, c.has)
		}
	}
}

// Every door piece the reads compare is one setup's pieces script writes, a file or a link
// through piece or piece_link and a group in its loop, so a piece added to one list is in the
// other.
func TestDoorPiecesAreWhatSetupWrites(t *testing.T) {
	t.Parallel()
	s := DoorPiecesScript("deploy", "/opt/bin/devopsy")
	pieces := DoorPieces("deploy", "/opt/bin/devopsy")
	var groups []string
	files := 0
	for _, p := range pieces {
		if p.Group != "" {
			groups = append(groups, p.Group)
			continue
		}
		files++
		call := "piece " + p.Path + " "
		if p.Link != "" {
			call = "piece_link '" + p.Link + "' " + p.Path + "\n"
		}
		if !strings.Contains(s, call) {
			t.Errorf("setup writes no %s as %q", p.Path, call)
		}
	}
	if !strings.Contains(s, "for g in "+strings.Join(groups, " ")+"; do") {
		t.Errorf("setup makes not the groups %v", groups)
	}
	if n := len(regexp.MustCompile(`(?m)^(if )?piece(_link)? `).FindAllString(s, -1)); n != files {
		t.Errorf("setup writes %d pieces, %d compared", n, files)
	}
}

// A host piece lands only when it is missing or differs, and only once it passed its check:
// a sudoers file or a sshd drop-in that does not parse breaks every sudo, or every login, on
// the server. One that is the same is left as it is, which is how add knows nothing changed
// (no reboot asked), and one whose mode alone differs gets its mode back with nothing
// reported (keep: leaving the admin's); one refused leaves what was there, and nothing
// beside it.
func TestHostPut(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	f := filepath.Join(dir, "piece")
	put := func(check, content string) (int, string) {
		t.Helper()
		c := exec.Command("sh", "-c", "set -eu\n"+hostPut+`put "$1" 640 "$2" "$3"`, "sh", f, check, content)
		out, _ := c.CombinedOutput()
		return c.ProcessState.ExitCode(), string(out)
	}
	holds := func(what, want string) {
		t.Helper()
		data, _ := os.ReadFile(f)
		entries, _ := os.ReadDir(dir)
		if string(data) != want || len(entries) > 1 || (want == "" && len(entries) != 0) {
			t.Errorf("%s: the piece holds %q, want %q, among %d files", what, data, want, len(entries))
		}
	}
	// The check reads the new content, at the path it is given, before it lands.
	seen := `grep -qx "rule one" "$1" && [ "$1" != ` + Quote(f) + ` ]`
	if code, out := put(seen, "rule one\n"); code != 0 {
		t.Fatalf("a missing piece (%d): %s", code, out)
	}
	holds("a missing piece", "rule one\n")
	if fi, err := os.Stat(f); err != nil || fi.Mode().Perm() != 0o640 {
		t.Errorf("its mode: %v (%v)", fi.Mode(), err)
	}
	// The same again changes nothing, and says so by failing, with no check run.
	before, _ := os.Stat(f)
	if code, out := put("exit 9", "rule one\n"); code != 1 {
		t.Errorf("the same piece again (%d): %s", code, out)
	}
	if after, _ := os.Stat(f); !os.SameFile(before, after) {
		t.Error("the same piece was written again")
	}
	holds("the same piece again", "rule one\n")
	// A check's words show only when it refuses (sudo-rs's visudo says "parsed OK" even with -q).
	if code, out := put("echo near line 1 >&2; false", "rule two, broken\n"); code != RootPutRefused || !strings.Contains(out, "did not pass its check") || !strings.Contains(out, "near line 1") {
		t.Errorf("a piece its check refuses (%d): %s", code, out)
	}
	holds("a piece its check refuses", "rule one\n")
	if code, out := put("echo parsed OK", "rule two\n"); code != 0 || out != "" {
		t.Errorf("a piece that differs (%d): %q", code, out)
	}
	holds("a piece that differs", "rule two\n")
	// The same text in another mode (a loader that lost its exec bit) gets its mode back,
	// with no check run, and reports no new text, which callers read as a reboot or a reload.
	if err := os.Chmod(f, 0o600); err != nil {
		t.Fatal(err)
	}
	if code, out := put("exit 9", "rule two\n"); code != 1 {
		t.Errorf("the same piece in another mode (%d): %s", code, out)
	}
	if fi, err := os.Stat(f); err != nil || fi.Mode().Perm() != 0o640 {
		t.Errorf("its mode put back: %v (%v)", fi.Mode(), err)
	}
	holds("a piece whose mode was put back", "rule two\n")
	// A link to the same text in the same mode is left as it is; in another mode, a file of
	// devopsy's takes its place, the file it names untouched: a file devopsy may not own, whose
	// mode the read would otherwise call wrong at every run.
	target := filepath.Join(t.TempDir(), "named")
	write(t, target, "rule two\n")
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []os.FileMode{0o640, 0o600} {
		if err := os.Chmod(target, mode); err != nil {
			t.Fatal(err)
		}
		c := exec.Command("sh", "-c", "set -eu\n"+hostPut+`put "$1" 640 true "$2"`, "sh", link, "rule two\n")
		out, _ := c.CombinedOutput()
		fi, err := os.Lstat(link)
		if err != nil {
			t.Fatal(err)
		}
		if mode == 0o640 && (c.ProcessState.ExitCode() != 1 || fi.Mode()&os.ModeSymlink == 0) {
			t.Errorf("a link to the same text in the same mode (%d, %v): %s", c.ProcessState.ExitCode(), fi.Mode(), out)
		}
		if mode == 0o600 && (c.ProcessState.ExitCode() != 0 || fi.Mode()&os.ModeSymlink != 0 || fi.Mode().Perm() != 0o640) {
			t.Errorf("a link to the same text in another mode (%d, %v): %s", c.ProcessState.ExitCode(), fi.Mode(), out)
		}
	}
	if fi, err := os.Stat(target); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("the linked file's mode: %v (%v)", fi.Mode(), err)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	// keep: leaves the mode its admin gave it.
	if err := os.Chmod(f, 0o600); err != nil {
		t.Fatal(err)
	}
	c := exec.Command("sh", "-c", "set -eu\n"+hostPut+`put "$1" keep:640 true "$2"`, "sh", f, "rule two\n")
	if out, _ := c.CombinedOutput(); c.ProcessState.ExitCode() != 1 {
		t.Errorf("keep: on the same text (%d): %s", c.ProcessState.ExitCode(), out)
	}
	if fi, err := os.Stat(f); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("keep: changed the admin's mode: %v (%v)", fi.Mode(), err)
	}
	if err := os.Chmod(f, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(f); err != nil {
		t.Fatal(err)
	}
	if code, _ := put("false", "broken\n"); code != RootPutRefused {
		t.Errorf("a first piece its check refuses: exit %d", code)
	}
	holds("a first piece its check refuses", "")
	// A move that fails (a full disk, a read-only file system) inside an if is the run's
	// failure, never the same text.
	bin := t.TempDir()
	write(t, filepath.Join(bin, "mv"), "#!/bin/sh\nexit 1\n")
	if err := os.Chmod(filepath.Join(bin, "mv"), 0o755); err != nil {
		t.Fatal(err)
	}
	c = exec.Command("sh", "-c", "set -eu\n"+hostPut+`if put "$1" 640 true "$2"; then echo put; else echo same; fi`, "sh", f, "rule three\n")
	c.Env = append(os.Environ(), "PATH="+bin+":/usr/bin:/bin")
	moved, _ := c.CombinedOutput()
	if code := c.ProcessState.ExitCode(); code != RootPutUnwritten || !strings.Contains(string(moved), "could not be written") || strings.Contains(string(moved), "same") {
		t.Errorf("a move that fails (%d): %s", code, moved)
	}
	holds("a move that failed", "")
}

// add refuses a host whose sshd would not take its drop-in for the project user: a sshd_config
// with no Include of sshd_config.d, or with it below a Match, parses (sshd -t) and leaves the
// user on its own ~/.ssh/authorized_keys, where a leaked key adds a second one that outlives
// its rotation and remove, and one whose login settings another value read first overrides.
// What sshd resolves for that user says (sshd -T). Each login setting is a line of the drop-in
// and checked alone, each forwarding's beside DisableForwarding: sshd before OpenSSH 10.0 still
// forwarded X11 and an agent under DisableForwarding alone, and before 10.4 a tunnel, so a line
// dropped as covered would give that forwarding back on such a server, drop-in and check both
// silent. sshd -T's keywords are read whatever their case, as OpenSSH 10.4 and later print them
// capitalised (sshdDump104), and a value keeps its case: a user in another case is another user.
func TestDoorSSHDTakes(t *testing.T) {
	t.Parallel()
	login := []string{"permituserrc no", "disableforwarding yes", "allowagentforwarding no", "x11forwarding no",
		"permittunnel no", "allowtcpforwarding no", "allowstreamlocalforwarding no"}
	taken := "authorizedkeyscommand " + DoorKeysCommand + " %u\nauthorizedkeyscommanduser deploy\nauthorizedkeysfile none\n" +
		strings.Join(login, "\n") + "\n"
	cases := map[string]struct {
		effective string
		ok        bool
	}{
		"taken":            {taken, true},
		"no include":       {"authorizedkeyscommand none\nauthorizedkeyscommanduser none\nauthorizedkeysfile .ssh/authorized_keys .ssh/authorized_keys2\n", false},
		"another's user":   {strings.Replace(taken, "user deploy", "user nobody", 1), false},
		"its own keys too": {strings.Replace(taken, "authorizedkeysfile none", "authorizedkeysfile none .ssh/authorized_keys", 1), false},
		// sshd -T as OpenSSH up to 10.3 prints it, and as 10.4 and later do.
		"all of it, lowercase":   {strings.ToLower(sshdDump104), true},
		"all of it, capitalised": {sshdDump104, true},
		// What must still refuse, in that case.
		"capitalised, no include": {strings.NewReplacer("AuthorizedKeysFile none", "AuthorizedKeysFile .ssh/authorized_keys .ssh/authorized_keys2",
			"AuthorizedKeysCommand "+DoorKeysCommand+" %u", "AuthorizedKeysCommand none", "AuthorizedKeysCommandUser deploy", "AuthorizedKeysCommandUser none").Replace(sshdDump104), false},
		"capitalised, its own keys too":           {strings.Replace(sshdDump104, "AuthorizedKeysFile none", "AuthorizedKeysFile none .ssh/authorized_keys", 1), false},
		"capitalised, a user in another case":     {strings.Replace(sshdDump104, "AuthorizedKeysCommandUser deploy", "AuthorizedKeysCommandUser Deploy", 1), false},
		"capitalised, a command in another case":  {strings.Replace(sshdDump104, DoorKeysCommand+" %u", strings.ToUpper(DoorKeysCommand)+" %u", 1), false},
		"capitalised, another value taken first":  {strings.Replace(sshdDump104, "PermitUserRC no", "PermitUserRC yes", 1), false},
		"capitalised, a forwarding taken first":   {strings.Replace(sshdDump104, "AllowAgentForwarding no", "AllowAgentForwarding yes", 1), false},
		"capitalised, a setting sshd never named": {strings.Replace(sshdDump104, "PermitTunnel no\n", "", 1), false},
	}
	dropIn := strings.ToLower(doorDropIn("deploy"))
	for _, l := range login {
		if !strings.Contains(dropIn, "\t"+l+"\n") {
			t.Errorf("the drop-in has no %q:\n%s", l, dropIn)
		}
		// Another value sshd took first from elsewhere: the user's ~/.ssh/rc, a forwarding.
		other := strings.NewReplacer(" no", " yes", " yes", " no").Replace(l)
		cases[other] = struct {
			effective string
			ok        bool
		}{strings.Replace(taken, l+"\n", other+"\n", 1), false}
	}
	for name, c := range cases {
		script := "sshd() { [ \"$1 $2\" = \"-T -C\" ] && [ \"$3\" = user=devopsy-shop,host=devopsy,addr=127.0.0.1 ] && printf '" + strings.ReplaceAll(c.effective, "%", "%%") + "'; }\nuser=devopsy-shop\n" + doorSSHDTakes("deploy")
		out, err := exec.Command("sh", "-c", script).CombinedOutput()
		if (err == nil) != c.ok {
			t.Errorf("%s: %v %s", name, err, out)
		}
	}
}

// devopsy's path goes into sudoers, which has no quoting, so add takes only a plain one, and
// into scripts quoted.
func TestDoorDevopsyPath(t *testing.T) {
	t.Parallel()
	for p, ok := range map[string]bool{"/home/devopsy/.local/bin/devopsy": true, "/opt/dev opsy/devopsy": false, "/opt/a,b/devopsy": false, "devopsy": false, "/opt/x=y/devopsy": false,
		// A glob's characters match other paths, # starts a comment and ! negates.
		"/opt/*/devopsy": false, "/opt/dev?psy": false, "/opt/[a]/devopsy": false, "/opt/#x/devopsy": false, "/opt/!x/devopsy": false} {
		if (DoorDevopsyPath(p) == nil) != ok {
			t.Errorf("%q: %v", p, !ok)
		}
	}
	if s := doorKeysCommand("/opt/bin/devopsy"); !strings.Contains(s, "exec '/opt/bin/devopsy' --authorized-keys") {
		t.Errorf("the keys command:\n%s", s)
	}
}

// A project user's tree is made by add, or is that user's already: a directory there that is
// another's (the deploy user's releases of the project, say) would hand that user what runs
// from it, whose entries it could then rename. A link is never followed.
func TestDoorTreeCheck(t *testing.T) {
	t.Parallel()
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	mine := filepath.Join(dir, "mine")
	if err := os.Mkdir(mine, 0o750); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(mine, link); err != nil {
		t.Fatal(err)
	}
	other := "root"
	if me.Username == "root" {
		t.Skip("as root, every tree is root's")
	}
	for _, c := range []struct {
		user, tree string
		ok         bool
	}{
		{me.Username, "", true},
		{me.Username, filepath.Join(dir, "missing"), true},
		{me.Username, mine, true},
		{other, mine, false},
		{me.Username, link, false},
		{"devopsy-nosuchuser", mine, false},
	} {
		out, err := exec.Command("sh", "-c", doorTreeCheck, "sh", c.user, c.tree).CombinedOutput()
		if (err == nil) != c.ok {
			t.Errorf("%s %s: %v %s", c.user, c.tree, err, out)
		}
	}
}

// The --ssh-keys scripts find the door's directory as DoorDir does, by the same variables: a
// script that ran without the server's devopsy would otherwise edit keys sshd never reads.
func TestDoorDirShell(t *testing.T) {
	t.Parallel()
	for _, env := range []map[string]string{
		{"HOME": "/home/devopsy"},
		{"HOME": "/home/devopsy", "XDG_CONFIG_HOME": "/xdg"},
		{"HOME": "/home/devopsy", "XDG_CONFIG_HOME": "/xdg", "DEVOPSY_HOME": "/dh"},
	} {
		c := exec.Command("sh", "-c", "set -u\n"+doorDirShell+"\nprintf '%s' \"$door\"")
		c.Env = nil
		for k, v := range env {
			c.Env = append(c.Env, k+"="+v)
		}
		out, err := c.Output()
		want := filepath.Join(filepath.Dir(userConfigFile(func(k string) string { return env[k] }, env["HOME"])), "door")
		if err != nil || string(out) != want {
			t.Errorf("%v: %q %v, want %q", env, out, err, want)
		}
	}
}

// add takes a Unix user only when it made it: one there already that is no project user (not
// in the group) is someone's account, the deploy user's if it is named devopsy-<project>, and
// adopting it would put it in the group (sshd then ignores its own keys, the firewall holds
// it) and hand its home to the door. One add made before, and remove kept, is taken again.
func TestDoorUserCheck(t *testing.T) {
	t.Parallel()
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	write(t, filepath.Join(bin, "id"), `#!/bin/sh
case "$1 $2" in
  "-u devopsy-shop") echo 10002 ;;
  "-nG devopsy-shop") echo "devopsy-shop `+DoorGroup+`" ;;
  *) exec /usr/bin/id "$@" ;;
esac
`)
	if err := os.Chmod(filepath.Join(bin, "id"), 0o755); err != nil {
		t.Fatal(err)
	}
	for who, ok := range map[string]bool{"devopsy-nosuchuser": true, "devopsy-shop": true, me.Username: false} {
		c := exec.Command("sh", "-c", doorUserCheck, "sh", who)
		c.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
		if out, err := c.CombinedOutput(); (err == nil) != ok {
			t.Errorf("%s: %v %s", who, err, out)
		}
	}
}

// The pieces' run has the live sshd read the door's drop-in where it has not, by its pid file
// being older than the drop-in: a reload of the active service whose main process is that
// pid's, whatever its name, confirmed by sshd writing its pid file again; nothing for a drop-in
// sshd read already (its mode alone changed: a hardening script's 600 on sshd_config.d) or with
// no sshd listening (no pid file). A reload it cannot do (no service runs that sshd, or one
// whose command is no sshd, a pid file left), one systemd refuses and an sshd that does not
// come back are errors, the run exiting RootSaid; an sshd still running whose pid file was not
// written again is a warning. A drop-in this run wrote is one the listening sshd has not read,
// whatever the times say: a pid file dated ahead of the clock (a clock stepped back since sshd
// started) would make the new drop-in the older file. A reload is confirmed only by sshd writing
// its pid file again, never by the file's time against the clock: one dated ahead is newer than
// any mark the run makes before a reload sshd did not act on. The script's own lines for the
// drop-in run here, under a host root, against a fake sshd and systemctl.
func TestDoorPiecesScriptReloadsSSHD(t *testing.T) {
	t.Parallel()
	type state struct{ noPid, refuse, stuck, inactive, otherCommand, noSystemd, ahead bool }
	run := func(st state, keep string) (out string, code int, host string) {
		t.Helper()
		host = keep
		if host == "" {
			host = t.TempDir()
		}
		bin := filepath.Join(host, "bin")
		pid := filepath.Join(host, "run", "sshd.pid")
		flag := func(b bool) string {
			if b {
				return "1"
			}
			return ""
		}
		command := "{ path=/usr/sbin/sshd ; argv[]=/usr/sbin/sshd -D }"
		if st.otherCommand {
			command = "{ path=/usr/sbin/cron ; argv[]=/usr/sbin/cron -f }"
		}
		active := "active"
		if st.inactive {
			active = "failed"
		}
		for name, body := range map[string]string{
			"sshd": `case $1 in -T) [ -n "` + flag(st.noPid) + `" ] || echo "pidfile /run/sshd.pid" ;; esac`,
			// sshd writes its pid file again at a reload, later than the drop-in.
			"systemctl": `case "$*" in
  "show --type=service --state=active -p Id -p MainPID *") printf 'Id=cron.service\nMainPID=10\n\nId=ssh.service\nMainPID=4242\n' ;;
  "show -p ExecStart --value ssh.service") echo '` + command + `' ;;
  "show -p MainPID --value ssh.service") echo 4242 ;;
  "show -p ActiveState --value ssh.service") echo ` + active + ` ;;
  "reload ssh.service")
    echo reload >>"` + host + `/reloads"
    [ -z "` + flag(st.refuse) + `" ] || { echo "Job for ssh.service failed" >&2; exit 1; }
    [ -n "` + flag(st.stuck) + `" ] || touch "` + pid + `" ;;
esac`,
			"sleep": ":",
		} {
			write(t, filepath.Join(bin, name), "#!/bin/sh\n"+body+"\n")
			if err := os.Chmod(filepath.Join(bin, name), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		writeMountFakes(t, bin)
		if err := os.MkdirAll(filepath.Join(host, "tmp"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(host, filepath.Dir(DoorSSHDropIn)), 0o755); err != nil {
			t.Fatal(err)
		}
		// systemd the host's init, unless the state says not.
		if !st.noSystemd {
			if err := os.MkdirAll(filepath.Join(host, "run", "systemd", "system"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if keep == "" {
			// An sshd started before the drop-in, or with its pid file an hour ahead of the clock.
			write(t, pid, "4242\n")
			// The sshd of the pid file runs.
			if err := os.MkdirAll(filepath.Join(filepath.Dir(filepath.Dir(pid)), "proc", "4242"), 0o755); err != nil {
				t.Fatal(err)
			}
			at := time.Now().Add(-time.Hour)
			if st.ahead {
				at = time.Now().Add(time.Hour)
			}
			if err := os.Chtimes(pid, at, at); err != nil {
				t.Fatal(err)
			}
		}
		out, code = dropInRun(t, host, bin)
		return out, code, host
	}
	reloads := hostReloads
	// The control: a new drop-in, sshd listening, reloaded and confirmed.
	out, code, host := run(state{}, "")
	if code != 0 || !strings.Contains(out, SetupPut+" "+DoorSSHDropIn+"\n") || !strings.Contains(out, DoorSSHDReloaded+" ssh.service\n") || reloads(host) != 1 {
		t.Fatalf("a new drop-in (%d, %d reloads):\n%s", code, reloads(host), out)
	}
	// The same, sshd's pid file dated ahead of the clock: the drop-in this run wrote, reloaded.
	if out, code, host := run(state{ahead: true}, ""); code != 0 || !fileThere(filepath.Join(host, DoorSSHDropIn)) || !strings.Contains(out, SetupPut+" "+DoorSSHDropIn+"\n") ||
		!strings.Contains(out, DoorSSHDReloaded+" ssh.service\n") || reloads(host) != 1 {
		t.Errorf("a new drop-in under a pid file dated ahead of the clock (%d, %d reloads):\n%s", code, reloads(host), out)
	}
	// The same drop-in again, and in another mode: sshd read it, no reload.
	if out, code, _ := run(state{}, host); code != 0 || out != "" || reloads(host) != 1 {
		t.Errorf("the same drop-in again (%d, %d reloads):\n%s", code, reloads(host), out)
	}
	if err := os.Chmod(filepath.Join(host, DoorSSHDropIn), 0o600); err != nil {
		t.Fatal(err)
	}
	// Its mode set back, said, with no reload: no new text.
	if out, code, _ := run(state{}, host); code != 0 || out != DoorPieceMode+" "+DoorSSHDropIn+" 644\n" || reloads(host) != 1 {
		t.Errorf("the drop-in's text as devopsy's, its mode 600 (%d, %d reloads):\n%s", code, reloads(host), out)
	}
	if fi, err := os.Stat(filepath.Join(host, DoorSSHDropIn)); err != nil || fi.Mode().Perm() != 0o644 {
		t.Errorf("the drop-in's mode set back: %v (%v)", fi.Mode(), err)
	}
	for name, c := range map[string]struct {
		st      state
		code    int
		said    string
		reloads int
	}{
		"no sshd listening": {state{noPid: true}, 0, "", 0},
		// No systemd to reload through: the admin's to reload, the pieces put all the same.
		"no systemd":              {state{noSystemd: true}, 0, "warning: " + SSHDBehindMsg + ": devopsy reloads it only through systemd", 0},
		"no sshd's service":       {state{otherCommand: true}, RootSaid, "error: sshd runs under no service devopsy found", 0},
		"a reload refused":        {state{refuse: true}, RootSaid, "error: systemd did not reload ssh.service", 1},
		"an sshd not back, gone":  {state{stuck: true, inactive: true}, RootSaid, "error: sshd did not come back from its reload (ssh.service)", 1},
		"an sshd not back, there": {state{stuck: true}, 0, "warning: devopsy cannot tell whether sshd read", 1},
		// The reload systemd ran, and sshd did not act on, under a pid file an hour ahead.
		"an sshd not back, there, its pid file dated ahead": {state{stuck: true, ahead: true}, 0, "warning: devopsy cannot tell whether sshd read", 1},
	} {
		out, code, host := run(c.st, "")
		// The reload's mark goes however the run ends, a reload refused included.
		if left, _ := filepath.Glob(filepath.Join(host, "run", "devopsy-sshd-reload.*")); len(left) > 0 {
			t.Errorf("%s: the reload's mark left on the host: %v", name, left)
		}
		pending := strings.Contains(out, "\n"+DoorSSHDPending+"\n")
		if code != c.code || reloads(host) != c.reloads || !strings.Contains(out, c.said) || pending != (c.said != "") || strings.Contains(out, DoorSSHDReloaded) ||
			!fileThere(filepath.Join(host, DoorSSHDropIn)) {
			t.Errorf("%s (%d, %d reloads):\n%s", name, code, reloads(host), out)
		}
	}
}

// Each piece --project-users setup's pieces run puts ends the run when it cannot be written (a
// full disk, a read-only file system), as each is called: put's exit 5 goes through its
// `|| :` and its if, never read as the same text, so no step after it runs on a piece missing.
func TestDoorPiecesScriptStopsAtAPieceNotWritten(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	for name, body := range map[string]string{"mv": "#!/bin/sh\nexit 1\n", "visudo": "#!/bin/sh\n", "sshd": "#!/bin/sh\n"} {
		write(t, filepath.Join(bin, name), body)
		if err := os.Chmod(filepath.Join(bin, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Each call from its start to its end, its quoted text across lines: put's own lines and
	// what it is called by.
	script := DoorPiecesScript("deploy", "/opt/bin/devopsy")
	n := 0
	for _, at := range regexp.MustCompile(`(?m)^\s*(if )?(put|piece) `).FindAllStringIndex(script, -1) {
		call := script[at[0]:]
		cut := min(strings.Index(call+" || :\n", " || :\n"), strings.Index(call+"; then\n", "; then\n"))
		if cut == len(call) {
			t.Fatalf("a put called otherwise than in an if or with || : (a pipeline or $(...) keeps its exit): %.80s", call)
		}
		ifCall := strings.HasPrefix(strings.TrimSpace(call), "if ")
		name, args, _ := strings.Cut(strings.TrimPrefix(strings.TrimSpace(call[:cut]), "if "), " ")
		target, args, _ := strings.Cut(args, " ")
		if target == `"$host_root$pp"` {
			continue // piece's own put (doorPieceSh)
		}
		n++
		piece := name + ` "$1" ` + args
		if ifCall {
			piece = "if " + piece + "; then :; fi"
		} else {
			piece += " || :"
		}
		f := filepath.Join(t.TempDir(), filepath.Base(target))
		c := exec.Command("sh", "-c", "set -eu\nhost_root=\n"+hostPut+doorPieceSh+piece+"\necho after", "sh", f)
		c.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
		out, _ := c.CombinedOutput()
		if code := c.ProcessState.ExitCode(); code != RootPutUnwritten || !strings.Contains(string(out), "could not be written") || strings.Contains(string(out), "after") {
			t.Errorf("%s, not written (%d): %s", target, code, out)
		}
	}
	if n < 3 {
		t.Errorf("%d pieces put, want the sudoers rule, the keys command and the sshd drop-in at least", n)
	}
}

// A destroy's host step deletes the project user only while it is there and in the project
// users' group (a rerun finds it gone), saying what userdel says only when it fails, then the
// tree and the home by their paths, each only as a directory: a link the user made there is
// left, and so is what it points to.
func TestDoorUserDeleteScript(t *testing.T) {
	t.Parallel()
	if out, err := exec.Command("sh", "-n", "-c", DoorUserDeleteScript).CombinedOutput(); err != nil {
		t.Fatalf("sh -n: %v\n%s", err, out)
	}
	// groupLine is the user's group as getent gives it once the user is deleted, "" for none:
	// a host that keeps a user's group leaves it.
	groupLine := ""
	groupGone := func() bool { return true }
	fails := false
	run := func(group string, tree, home string) (string, int, string) {
		t.Helper()
		bin, users := t.TempDir(), t.TempDir()
		write(t, filepath.Join(users, "devopsy-shop"), "")
		if fails {
			write(t, filepath.Join(users, "fail"), "")
		}
		if groupLine != "" {
			write(t, filepath.Join(users, "group-devopsy-shop"), groupLine)
		}
		groupGone = func() bool { return !fileThere(filepath.Join(users, "group-devopsy-shop")) }
		for name, body := range map[string]string{
			"id": `case "$1" in -u) [ -e "` + users + `/$2" ] ;; -nG) echo "$2 ` + group + `" ;; esac`,
			"userdel": `[ ! -e "` + users + `/fail" ] || { echo "userdel: user $2 is currently used by process 1" >&2; exit 8; }
[ "$1" = -r ] && rm "` + users + `/$2" && echo "userdel: $2 mail spool (/var/mail/$2) not found" >&2`,
			"getent":   `[ "$1" = group ] && cat "` + users + `/group-$2" 2>/dev/null`,
			"groupdel": `rm "` + users + `/group-$1"`,
		} {
			write(t, filepath.Join(bin, name), "#!/bin/sh\n"+body+"\n")
			if err := os.Chmod(filepath.Join(bin, name), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		c := exec.Command("sh", "-c", DoorUserDeleteScript, "sh", "devopsy-shop", "59999", tree, home)
		c.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
		out, _ := c.CombinedOutput()
		gone := "deleted"
		if _, err := os.Stat(filepath.Join(users, "devopsy-shop")); err == nil {
			gone = "kept"
		}
		return string(out), c.ProcessState.ExitCode(), gone
	}
	dir := t.TempDir()
	tree, home := filepath.Join(dir, "shop"), filepath.Join(dir, "devopsy-shop")
	write(t, filepath.Join(tree, "prod", "db"), "x")
	write(t, filepath.Join(home, ".profile"), "x")
	// userdel's own words show only when it fails: a missing mail spool is no failure.
	if out, code, user := run(DoorGroup, tree, home); code != 0 || user != "deleted" || fileThere(tree) || fileThere(home) || out != "" {
		t.Errorf("a project user (%d): user %s, tree %v, home %v:\n%s", code, user, fileThere(tree), fileThere(home), out)
	}
	fails = true
	if out, code, user := run(DoorGroup, "", ""); code != 8 || user != "kept" || out != "userdel: user devopsy-shop is currently used by process 1\n" {
		t.Errorf("userdel failing (%d): user %s:\n%s", code, user, out)
	}
	fails = false
	// Run again with nothing left, nothing fails.
	if out, code, _ := run(DoorGroup, tree, home); code != 0 {
		t.Errorf("run again (%d):\n%s", code, out)
	}
	if out, code, user := run("users", "", ""); code != 1 || user != "kept" || !strings.Contains(out, "is no project user") {
		t.Errorf("no project user (%d): %s:\n%s", code, user, out)
	}
	// The group of its name userdel left goes when it is the project user's (in the range, no
	// member), so an add takes no id for it again; another stays, said.
	groupLine = "devopsy-shop:x:59999:\n"
	if out, code, _ := run(DoorGroup, "", ""); code != 0 || !groupGone() {
		t.Errorf("a group left by userdel (%d), gone %v:\n%s", code, groupGone(), out)
	}
	groupLine = "devopsy-shop:x:59999:alice\n"
	if out, code, _ := run(DoorGroup, "", ""); code != 0 || groupGone() || !strings.Contains(out, "left as it is") {
		t.Errorf("a group with a member (%d), gone %v:\n%s", code, groupGone(), out)
	}
	groupLine = ""
	target := t.TempDir()
	write(t, filepath.Join(target, "keep"), "x")
	if err := os.Symlink(target, tree); err != nil {
		t.Fatal(err)
	}
	if out, code, _ := run(DoorGroup, tree, ""); code != 1 || !strings.Contains(out, "is a link, left") || !fileThere(filepath.Join(target, "keep")) || !fileThere(tree) {
		t.Errorf("a tree that is a link (%d):\n%s", code, out)
	}
}

// An add's host step goes on from a group of the user's name left with no user (a step cut
// between groupadd and useradd, an admin's userdel on a host that keeps a user's group), as it
// does from a user that is there: groupadd refuses a name that is there, and every add after
// would fail there, taking one more id of the range each time (takeProjectID). Only a group of
// the id given and no member is the user's left; any other is refused, no user made.
func TestDoorHostScriptGoesOnFromAGroupLeftWithNoUser(t *testing.T) {
	t.Parallel()
	script := DoorHostScript("deploy")
	from, to := strings.Index(script, "made=\n"), strings.Index(script, "  made=1\nfi\n")
	if from < 0 || to < from {
		t.Fatal("the script's making of the user was not found")
	}
	block := script[from : to+len("  made=1\nfi\n")]
	run := func(group string) (string, int, bool) {
		t.Helper()
		bin, state := t.TempDir(), t.TempDir()
		for name, body := range map[string]string{
			// As the real ones: id fails for a user not there, groupadd refuses a name there (9),
			// getent prints a group's line.
			"id":       `[ "$1" = -u ] && [ -e "` + state + `/user-$2" ]`,
			"getent":   `[ "$1" = group ] && cat "` + state + `/group-$2" 2>/dev/null`,
			"groupadd": `for a; do g=$a; done; [ ! -e "` + state + `/group-$g" ] || { echo "groupadd: group '$g' already exists" >&2; exit 9; }; echo "$g:x:$2:" >"` + state + `/group-$g"`,
			"useradd":  `for a; do u=$a; done; : >"` + state + `/user-$u"`,
			"usermod":  `:`,
		} {
			write(t, filepath.Join(bin, name), "#!/bin/sh\n"+body+"\n")
			if err := os.Chmod(filepath.Join(bin, name), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		write(t, filepath.Join(state, "group-devopsy-shop"), group)
		c := exec.Command("sh", "-c", "set -eu\nuser=$1 id=$2 group="+DoorGroup+"\n"+block+"echo \"made=$made\"\n", "sh", "devopsy-shop", "50002")
		c.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
		out, _ := c.CombinedOutput()
		return string(out), c.ProcessState.ExitCode(), fileThere(filepath.Join(state, "user-devopsy-shop"))
	}
	// The group an add cut after groupadd left, its gid the id given (addProjectUser's
	// leftGroupID).
	if out, code, made := run("devopsy-shop:x:50002:\n"); code != 0 || !strings.Contains(out, "made=1") || !made {
		t.Errorf("an add over a group left with no user (%d), its user made %v:\n%s", code, made, out)
	}
	// One of another id, or with a member, is no project user's left: refused, no user made.
	for _, g := range []string{"devopsy-shop:x:50001:\n", "devopsy-shop:x:50002:alice\n"} {
		if out, code, made := run(g); code != 1 || made || !strings.Contains(out, "no project user's left") {
			t.Errorf("an add over %q (%d), its user made %v:\n%s", g, code, made, out)
		}
	}
}

// refusesAnotherFile is an sshd whose check refuses a file of the admin's, whatever the drop-in
// says.
const refusesAnotherFile = `echo "/etc/ssh/sshd_config.d/zz.conf: line 1: Bad configuration option: Bogus" >&2; exit 255`

// refusesDevopsysDropIn is an sshd under sshdHost whose check refuses this devopsy's drop-in (an
// option of it this sshd does not know), read through a link as sshd reads it, and whose sshd -T
// names its pid file.
const refusesDevopsysDropIn = `case $1 in
  -T) echo "pidfile /run/sshd.pid" ;;
  -t) if grep -q AuthorizedKeysCommandUser "$(dirname "$0")/..` + DoorSSHDropIn + `" 2>/dev/null; then
      echo "` + DoorSSHDropIn + `: line 6: Bad configuration option: DisableForwarding" >&2; exit 255
    fi ;;
esac`

// writeFakes writes an executable fake into bin for each name, its body a shell script's.
func writeFakes(t *testing.T, bin string, fakes map[string]string) {
	t.Helper()
	for name, body := range fakes {
		write(t, filepath.Join(bin, name), "#!/bin/sh\n"+body+"\n")
		if err := os.Chmod(filepath.Join(bin, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

// sshdHost is a host root for the pieces' read and run: an sshd that listens (pid 4242, its
// pid file /run/sshd.pid dated pidAt), run by systemd's ssh.service, whose reload has sshd
// write its pid file again and is counted in the host's reloads file (hostReloads); sshd's own
// body is sshd.
func sshdHost(t *testing.T, sshd string, pidAt time.Time) (host, bin string) {
	t.Helper()
	host = t.TempDir()
	bin = filepath.Join(host, "bin")
	pid := filepath.Join(host, "run", "sshd.pid")
	writeFakes(t, bin, map[string]string{
		"sshd": sshd,
		"systemctl": `case "$*" in
  "show --type=service --state=active -p Id -p MainPID *") printf 'MainPID=4242\nId=ssh.service\n' ;;
  "show -p ExecStart --value ssh.service") echo '{ path=/usr/sbin/sshd ; argv[]=/usr/sbin/sshd -D }' ;;
  "show -p MainPID --value ssh.service") echo 4242 ;;
  "show -p ActiveState --value ssh.service") echo active ;;
  "reload ssh.service") echo reload >>"` + host + `/reloads"; touch "` + pid + `" ;;
esac`,
		"sleep": ":",
	})
	writeMountFakes(t, bin)
	write(t, pid, "4242\n")
	for _, dir := range []string{"proc/4242", "run/systemd/system", "tmp", filepath.Dir(DoorSSHDropIn)} {
		if err := os.MkdirAll(filepath.Join(host, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chtimes(pid, pidAt, pidAt); err != nil {
		t.Fatal(err)
	}
	return host, bin
}

// writeMountFakes writes into bin the unshare and mount the drop-in's check runs under
// (testfile.MountFakes).
func writeMountFakes(t *testing.T, bin string) {
	t.Helper()
	for name, script := range testfile.MountFakes {
		write(t, filepath.Join(bin, name), script)
		if err := os.Chmod(filepath.Join(bin, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

// hostReloads is how many times systemd reloaded sshd on a test's host, by its reloads file.
func hostReloads(host string) int {
	b, _ := os.ReadFile(filepath.Join(host, "reloads"))
	return strings.Count(string(b), "reload")
}

// sshdRead is what DoorPiecesRead finds of sshd on host, no piece asked.
func sshdRead(t *testing.T, host, bin string) DoorHost {
	t.Helper()
	c := exec.Command("sh", append([]string{"-c", DoorPiecesRead, "sh"}, DoorPiecesArgs(host, false, nil)...)...)
	c.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
	out, err := c.Output()
	if err != nil {
		t.Fatalf("the read: %v\n%s", err, out)
	}
	h, err := DoorPiecesStale(nil, string(out))
	if err != nil {
		t.Fatalf("the read's lines: %v\n%q", err, out)
	}
	return h
}

// dropInRun runs the pieces script's own lines for sshd's drop-in, its check and its writing
// on, the groups and the other pieces left out, under host as the host root with bin first in
// PATH: what it said, and its exit.
func dropInRun(t *testing.T, host, bin string) (string, int) {
	t.Helper()
	s := DoorPiecesScript("deploy", "/opt/bin/devopsy")
	check, groups, write := strings.Index(s, "\ndrop_in_takes "), strings.Index(s, "\nfor g in "), strings.Index(s, "\nwrote=\n")
	if check < 0 || groups < check || write < groups {
		t.Fatalf("the drop-in's lines not found in the pieces script:\n%s", s)
	}
	c := exec.Command("sh", "-c", "set -eu\nhost_root="+host+"\n"+sshdDump+sshdSaid+dropInTakes+s[check:groups]+"\n"+hostPut+doorPieceSh+s[write:])
	c.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
	out, _ := c.CombinedOutput()
	return string(out), c.ProcessState.ExitCode()
}

// dropInRead runs the pieces' read for sshd's drop-in alone under host as the host root, with
// bin first in PATH: what it read of the drop-in, sshd and the drop-in's check.
func dropInRead(t *testing.T, host, bin string) DoorHost {
	t.Helper()
	drop := []DoorPiece{doorDropInPiece("deploy", "/opt/bin/devopsy")}
	c := exec.Command("sh", append([]string{"-c", DoorPiecesRead, "sh"}, DoorPiecesArgs(host, true, drop)...)...)
	c.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
	out, err := c.Output()
	if err != nil {
		t.Fatalf("the read: %v\n%s", err, out)
	}
	h, err := DoorPiecesStale(drop, string(out))
	if err != nil {
		t.Fatalf("the read's lines: %v\n%q", err, out)
	}
	return h
}

// hostTree is every entry under host, a line each: its path, type, mode, modification time,
// link target and text, by which a host left as it was is told.
func hostTree(t *testing.T, host string) string {
	t.Helper()
	var b strings.Builder
	_ = filepath.WalkDir(host, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == host {
			return nil
		}
		fi, err := os.Lstat(p)
		if err != nil {
			return nil
		}
		target, _ := os.Readlink(p)
		text := ""
		if fi.Mode().IsRegular() {
			text = readFile(p)
		}
		fmt.Fprintf(&b, "%s %v %d %q %q\n", strings.TrimPrefix(p, host), fi.Mode(), fi.ModTime().UnixNano(), target, text)
		return nil
	})
	return b.String()
}

// sshd's check of devopsy's drop-in sees the host's /run, where an Include, a host key or a
// socket may be, unless sshd says its privilege separation directory is missing (a socket's sshd
// not started yet): only then does a tmpfs over that directory's parent give it one, wherever
// sshd says it is, the host left as it was. Its name is sshd's own, never a distribution's.
func TestDoorDropInCheckGivesSSHDItsDirectoryOnlyWhereItSaysSo(t *testing.T) {
	t.Parallel()
	for name, needs := range map[string]string{
		// No /run/sshd on the host, which this sshd does not use: it reads the host's /run.
		"an sshd reading a file in /run":  `[ -f "$(dirname "$0")/../run/included.conf" ] || { echo "/etc/ssh/sshd_config line 1: Include /run/included.conf: not found" >&2; exit 255; }`,
		"an sshd missing /run/sshd":       `[ -d "$(dirname "$0")/../run/sshd" ] || { echo "Missing privilege separation directory: /run/sshd" >&2; exit 255; }`,
		"an sshd missing /var/empty/sshd": `[ -d "$(dirname "$0")/../var/empty/sshd" ] || { echo "Missing privilege separation directory: /var/empty/sshd" >&2; exit 255; }`,
	} {
		host, bin := sshdHost(t, "case $1 in\n  -T) echo \"pidfile /run/sshd.pid\" ;;\n  -t) "+needs+" ;;\nesac", time.Now().Add(-time.Hour))
		write(t, filepath.Join(host, "run", "included.conf"), "")
		if err := os.MkdirAll(filepath.Join(host, "var", "empty"), 0o755); err != nil {
			t.Fatal(err)
		}
		before := hostTree(t, host)
		if h := dropInRead(t, host, bin); !h.DropInTakes {
			t.Errorf("%s: the read's check %+v, want takes", name, h)
		}
		if after := hostTree(t, host); after != before {
			t.Errorf("%s: the read changed the host:\nbefore:\n%safter:\n%s", name, before, after)
		}
	}
}

// sshd's check of devopsy's drop-in, in the read and in the pieces' run before anything is
// written, runs on a copy of sshd's config the host never sees: whatever the drop-in there is (an
// admin's text, a link to a file a configuration tool keeps, a link to nothing, none, no
// sshd_config.d at all) and whatever sshd says, every file, link and time under the host root
// is as it was after the read, and after the run that sshd refuses, which says so with sshd's
// words, naming devopsy's drop-in only where sshd takes the host's config as it is, and writes
// nothing. A drop-in sshd takes is written by the run; a path the check cannot
// write (a directory, a link to one) or a mount refused is said, and nothing written.
func TestDoorDropInCheckLeavesTheHostAsItWas(t *testing.T) {
	t.Parallel()
	past := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	const site = "# kept by the site's configuration tool\nMatch Group devopsy-projects\n\tAuthorizedKeysFile none\n"
	const refusesBogus = `case $1 in -T) echo "pidfile /run/sshd.pid" ;; -t) ! grep -qs Bogus "$(dirname "$0")/..` + DoorSSHDropIn + `" || { echo "` + DoorSSHDropIn + `: line 2: Bad configuration option: Bogus" >&2; exit 255; } ;; esac`
	type want int
	const (
		takes want = iota
		refused
		unchecked
	)
	for name, c := range map[string]struct {
		old     string // the drop-in's text there before, "" for none
		link    string // what the drop-in there before links to, from its directory
		dir     bool   // a directory at the link's target, or at the drop-in's path
		noDir   bool   // no sshd_config.d on the host
		linked  string // a directory on the way to the drop-in moved elsewhere, a link to it left
		abs     bool   // that link absolute, else relative
		sshd    string
		noMount bool // mounts refused
		want    want
		said    string
	}{
		"an edited drop-in sshd refuses, devopsy's taken": {old: "# the admin's\nBogus yes\n", sshd: refusesBogus, want: takes},
		"another file sshd refuses":                       {old: "# the admin's\n", sshd: refusesAnotherFile, want: refused, said: "zz.conf: line 1: Bad configuration option: Bogus"},
		"devopsy's drop-in sshd refuses":                  {old: "# an older devopsy's\n", sshd: refusesDevopsysDropIn, want: refused, said: "line 6: Bad configuration option: DisableForwarding"},
		"no drop-in, another file":                        {sshd: refusesAnotherFile, want: refused, said: "Bogus"},
		"a link, another file":                            {old: site, link: "../site/devopsy.conf", sshd: refusesAnotherFile, want: refused, said: "Bogus"},
		"a link to nothing, another file":                 {link: "../site/devopsy.conf", sshd: refusesAnotherFile, want: refused, said: "Bogus"},
		"a link, devopsy's drop-in refused":               {old: site, link: "../site/devopsy.conf", sshd: refusesDevopsysDropIn, want: refused, said: "DisableForwarding"},
		"no sshd_config.d, another file":                  {noDir: true, sshd: refusesAnotherFile, want: refused, said: "Bogus"},
		"a directory at the drop-in's path":               {dir: true, sshd: refusesBogus, want: unchecked, said: DoorSSHDropIn + " is a directory"},
		"a link to a directory":                           {link: "../site", dir: true, sshd: refusesBogus, want: unchecked, said: DoorSSHDropIn + " is a directory"},
		"mounts refused":                                  {old: "# the admin's\n", sshd: refusesBogus, noMount: true, want: unchecked, said: "only root can do that"},
		// A directory on the way to the drop-in a link (a site keeping sshd's config elsewhere):
		// the check copies the directory the drop-in lands in as the host resolves it, so it
		// writes nothing through the link, and judges the drop-in there, where put writes it.
		"sshd_config.d an absolute link, another file":              {old: "# the admin's\n", linked: "etc/ssh/sshd_config.d", abs: true, sshd: refusesAnotherFile, want: refused, said: "Bogus"},
		"sshd_config.d a relative link, devopsy's taken":            {old: "# the admin's\nBogus yes\n", linked: "etc/ssh/sshd_config.d", sshd: refusesBogus, want: takes},
		"/etc/ssh an absolute link, devopsy's refused":              {old: "# an older devopsy's\n", linked: "etc/ssh", abs: true, sshd: refusesDevopsysDropIn, want: refused, said: "DisableForwarding"},
		"/etc/ssh a relative link, another file":                    {old: "# the admin's\n", linked: "etc/ssh", sshd: refusesAnotherFile, want: refused, said: "Bogus"},
		"/etc/ssh an absolute link, no sshd_config.d, another file": {noDir: true, linked: "etc/ssh", abs: true, sshd: refusesAnotherFile, want: refused, said: "Bogus"},
	} {
		host, bin := sshdHost(t, c.sshd, time.Now().Add(-time.Hour))
		if c.noMount {
			writeFakes(t, bin, map[string]string{"unshare": `shift; exec "$@"`})
		}
		dir := filepath.Join(host, filepath.Dir(DoorSSHDropIn))
		drop := filepath.Join(host, DoorSSHDropIn)
		if c.noDir {
			if err := os.Remove(dir); err != nil {
				t.Fatal(err)
			}
		}
		write(t, filepath.Join(host, "etc", "ssh", "sshd_config"), "Include /etc/ssh/sshd_config.d/*.conf\n")
		// What holds the text there before: the drop-in, or what its link names.
		file := drop
		if c.link != "" {
			file = filepath.Join(dir, c.link)
			if err := os.Symlink(c.link, drop); err != nil {
				t.Fatal(err)
			}
		}
		switch {
		case c.dir:
			if err := os.MkdirAll(file, 0o755); err != nil {
				t.Fatal(err)
			}
		case c.old != "":
			write(t, file, c.old)
		}
		if c.linked != "" {
			at := filepath.Join(host, c.linked)
			moved := filepath.Join(host, "srv", filepath.Base(c.linked))
			if err := os.MkdirAll(filepath.Dir(moved), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(at, moved); err != nil {
				t.Fatal(err)
			}
			to, err := filepath.Rel(filepath.Dir(at), moved)
			if c.abs {
				to = moved
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(to, at); err != nil {
				t.Fatal(err)
			}
		}
		for _, p := range []string{file, filepath.Join(host, "etc", "ssh", "sshd_config"), dir} {
			_ = os.Chtimes(p, past, past)
		}
		if c.link != "" {
			at := unix.NsecToTimeval(past.UnixNano())
			if err := unix.Lutimes(drop, []unix.Timeval{at, at}); err != nil {
				t.Fatal(err)
			}
		}
		before := hostTree(t, host)
		h := dropInRead(t, host, bin)
		got := map[want]bool{takes: h.DropInTakes, refused: h.DropInRefuses != "", unchecked: h.DropInUnchecked != ""}
		if !got[c.want] || len(slices.DeleteFunc(slices.Collect(maps.Values(got)), func(b bool) bool { return !b })) != 1 {
			t.Errorf("%s: the read's check %+v, want %v", name, h, c.want)
		}
		if said := h.DropInRefuses + h.DropInUnchecked; !strings.Contains(said, c.said) {
			t.Errorf("%s: what the read's check said, %q, does not hold %q", name, said, c.said)
		}
		if after := hostTree(t, host); after != before {
			t.Errorf("%s: the read changed the host:\nbefore:\n%safter:\n%s", name, before, after)
		}
		out, code := dropInRun(t, host, bin)
		if c.want == takes {
			if code != 0 || readFile(drop) != doorDropInPiece("deploy", "/opt/bin/devopsy").Text {
				t.Errorf("%s: a drop-in sshd takes not written (%d):\n%s", name, code, out)
			}
			continue
		}
		if code != RootSaid || !strings.Contains(out, c.said) || !strings.Contains(out, "devopsy changed nothing") {
			t.Errorf("%s: the run's refusal (%d) not said with %q:\n%s", name, code, c.said, out)
		}
		// The refusal names devopsy's drop-in only where sshd takes the host's config as it is.
		if own := strings.Contains(c.said, "DisableForwarding"); c.want == refused && strings.Contains(out, DropInRefusesMsg("")) != own {
			t.Errorf("%s: the run's refusal names devopsy's drop-in: %v, want %v:\n%s", name, !own, own, out)
		}
		if after := hostTree(t, host); after != before {
			t.Errorf("%s: the refused run changed the host:\nbefore:\n%safter:\n%s", name, before, after)
		}
	}
}

// sshdDump104 is what sshd -T prints of the settings devopsy reads, as OpenSSH 10.4 and later
// print them for a member of the door's group under devopsy's drop-in (sshd -T -C user=...):
// keywords in the capitals of sshd_config(5), where every release up to 10.3 printed them in
// lowercase. The values are as before.
const sshdDump104 = `Port 22
X11Forwarding no
PermitUserRC no
AllowTcpForwarding no
AllowAgentForwarding no
DisableForwarding yes
AllowStreamLocalForwarding no
PidFile /run/sshd.pid
AuthorizedKeysCommand ` + DoorKeysCommand + ` %u
AuthorizedKeysCommandUser deploy
AuthorizedKeysFile none
PermitTunnel no
`

// The pieces' run reloads no sshd on a config sshd refuses, its drop-in in sync and not
// written by this run (so with no sshd -t of the run's own for it): where sshd -T refuses too
// it prints nothing, so no pid file is known, and where it passes, sshd -t right before the
// reload refuses. A unit whose ExecReload is a bare kill -HUP has sshd re-exec on a config it
// refuses and exit, letting no new login in.
func TestDoorPiecesScriptReloadsNoSSHDOnAConfigItRefuses(t *testing.T) {
	t.Parallel()
	const refusal = `echo "/etc/ssh/sshd_config line 3: Bad configuration option: Bogus" >&2; exit 255`
	for name, sshd := range map[string]string{
		"sshd -T refusing too": refusal,
		"sshd -t alone":        "case $1 in\n  -T) echo \"pidfile /run/sshd.pid\" ;;\n  -t) " + refusal + " ;;\nesac",
	} {
		// The drop-in as this devopsy writes it, newer than what the live sshd read.
		host, bin := sshdHost(t, sshd, time.Now().Add(-time.Hour))
		write(t, filepath.Join(host, DoorSSHDropIn), doorDropIn("deploy"))
		if out, code := dropInRun(t, host, bin); hostReloads(host) != 0 {
			t.Errorf("%s: sshd reloaded %d times on a config it refuses (exit %d):\n%s", name, hostReloads(host), code, out)
		}
	}
}

// The pieces' run stops at a groupadd that fails (a gid range spent, a locked /etc/group),
// writing nothing after it and exiting non-zero: a groupadd before && in an and-or list is one
// set -e lets go, and the run would write the sudo rules and sshd's drop-in for a group that
// is not there, the setup counting its exit 0 as the step done.
func TestDoorPiecesScriptStopsAtAGroupNotMade(t *testing.T) {
	t.Parallel()
	host := t.TempDir()
	bin := filepath.Join(host, "bin")
	writeFakes(t, bin, map[string]string{
		"id":       `echo users`,
		"getent":   `exit 2`,
		"groupadd": `echo "groupadd: cannot lock /etc/group; try again later." >&2; exit 10`,
		"visudo":   `:`,
		"sshd":     `:`,
	})
	cmd := exec.Command("sh", "-c", DoorPiecesScript("deploy", "/opt/bin/devopsy"), "sh", host)
	cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
	out, _ := cmd.CombinedOutput()
	_, err := os.Stat(filepath.Join(host, DoorSudoers))
	if code := cmd.ProcessState.ExitCode(); code == 0 || err == nil {
		t.Errorf("groupadd failed, and the run went on (exit %d, sudo rules written: %v):\n%s", code, err == nil, out)
	}
}

// The read takes the live sshd for behind its config when any file of it changed since sshd
// last read it, not the drop-in alone: sshd reads the drop-in only as the rest of its config
// has it (the Include in sshd_config, what it reads before the drop-in), and add's fixes are
// edits of those files. Once made, nothing else says the sshd that listens has not read them.
func TestDoorPiecesReadSaysAnSSHDThatHasNotReadItsConfig(t *testing.T) {
	t.Parallel()
	for name, edit := range map[string]struct{ file, text string }{
		// add's fix for a sshd_config that includes no sshd_config.d.
		"the Include added to sshd_config": {"etc/ssh/sshd_config", "Include /etc/ssh/sshd_config.d/*.conf\nPermitRootLogin prohibit-password\n"},
		// add's fix for a setting an earlier file sets first for the project users' group.
		"a setting dropped from a file sshd reads first": {"etc/ssh/sshd_config.d/00-site.conf", "# Match Group devopsy-projects\n#\tPermitUserRC yes\n"},
	} {
		now := time.Now()
		// sshd reloaded an hour ago, after the drop-in and the rest of its config were written.
		host, bin := sshdHost(t, `case $1 in -T) echo "pidfile /run/sshd.pid" ;; esac`, now.Add(-time.Hour))
		for file, text := range map[string]string{
			DoorSSHDropIn:                        doorDropIn("deploy"),
			"etc/ssh/sshd_config":                "PermitRootLogin prohibit-password\n",
			"etc/ssh/sshd_config.d/00-site.conf": "Match Group devopsy-projects\n\tPermitUserRC yes\n",
		} {
			write(t, filepath.Join(host, file), text)
			if err := os.Chtimes(filepath.Join(host, file), now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
				t.Fatal(err)
			}
		}
		// sshd_config.d itself as old as its files: its time counts too (a file removed).
		if err := os.Chtimes(filepath.Join(host, "etc/ssh/sshd_config.d"), now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
			t.Fatal(err)
		}
		// The control: an sshd started after every file of its config has read them.
		if h := sshdRead(t, host, bin); !h.SSHDListens || h.SSHDBehind {
			t.Fatalf("%s: the control, an sshd started after its config and the drop-in: %+v", name, h)
		}
		// The admin's edit, as add's fix says, and sshd not reloaded.
		write(t, filepath.Join(host, edit.file), edit.text)
		if h := sshdRead(t, host, bin); !h.SSHDBehind {
			t.Errorf("%s since sshd started, and the read takes sshd for having read the door's drop-in: %+v", name, h)
		}
	}
}

// The read and the pieces' run find sshd's pid file whatever the case of sshd -T's keyword
// (PidFile from OpenSSH 10.4 on, pidfile before): sshd's keywords are case-insensitive, and
// with no pid file found every sshd reads as none listening, so the run would write the
// drop-in and reload nothing, and nothing would say sshd is behind its config.
func TestDoorPiecesFindSSHDsPidFileWhateverSSHDTsCase(t *testing.T) {
	t.Parallel()
	// try is the read of a host whose sshd started an hour ago and whose sshd_config changed
	// since, then the pieces' run there, which writes the drop-in: the reloads it made.
	try := func(dump string) (DoorHost, int, string) {
		t.Helper()
		now := time.Now()
		host, bin := sshdHost(t, `case $1 in -T) cat "$(dirname "$0")/sshd-T" ;; esac`, now.Add(-time.Hour))
		write(t, filepath.Join(bin, "sshd-T"), dump)
		config := filepath.Join(host, "etc/ssh/sshd_config")
		write(t, config, "Include /etc/ssh/sshd_config.d/*.conf\n")
		for file, age := range map[string]time.Duration{config: 30 * time.Minute, filepath.Join(host, "etc/ssh/sshd_config.d"): 2 * time.Hour} {
			if err := os.Chtimes(file, now.Add(-age), now.Add(-age)); err != nil {
				t.Fatal(err)
			}
		}
		h := sshdRead(t, host, bin)
		out, _ := dropInRun(t, host, bin)
		if _, err := os.Stat(filepath.Join(host, DoorSSHDropIn)); err != nil {
			t.Fatalf("the drop-in was not written: %v\n%s", err, out)
		}
		return h, hostReloads(host), out
	}
	// The control: the same lines in lowercase, as every OpenSSH up to 10.3 prints them.
	if h, reloads, out := try(strings.ToLower(sshdDump104)); !h.SSHDListens || !h.SSHDBehind || reloads != 1 || !strings.Contains(out, DoorSSHDReloaded+" ssh.service\n") {
		t.Fatalf("the control, sshd -T in lowercase: the read %+v, %d reloads:\n%s", h, reloads, out)
	}
	h, reloads, out := try(sshdDump104)
	if !h.SSHDListens || !h.SSHDBehind {
		t.Errorf("sshd -T names its pid file as OpenSSH 10.4 does (PidFile), and the read takes the sshd that listens behind its config for %+v", h)
	}
	if reloads != 1 || !strings.Contains(out, DoorSSHDReloaded+" ssh.service\n") {
		t.Errorf("sshd -T names its pid file as OpenSSH 10.4 does (PidFile), and the run wrote sshd's drop-in without having the sshd that listens read it (%d reloads):\n%s", reloads, out)
	}
}
