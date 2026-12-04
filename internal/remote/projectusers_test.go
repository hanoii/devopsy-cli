package remote

import (
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// What --project-users add runs as root on the host is POSIX sh, and what it writes names the
// deploy user and the devopsy it found: the door's two sudo rules, the script sshd runs, and
// sshd's block for the project users' group alone.
func TestDoorHostScript(t *testing.T) {
	t.Parallel()
	s := DoorHostScript("deploy", "/opt/bin/devopsy")
	if out, err := exec.Command("sh", "-n", "-c", s).CombinedOutput(); err != nil {
		t.Fatalf("sh -n: %v\n%s", err, out)
	}
	for _, want := range []string{
		"Cmnd_Alias DEVOPSY_DOOR = /opt/bin/devopsy --door *",
		// The session's hints alone come through the door's sudo, by name, and no pty of
		// sudo's own between the caller's terminal and the door: under sudo-rs's, a compose
		// exec's plugin stopped at its start, and nothing resumed it.
		`Defaults!DEVOPSY_DOOR env_reset, !env_keep, env_keep = "DEVOPSY_INTERNAL_ADDRESS DEVOPSY_INTERNAL_HINT_ADDRESS DEVOPSY_INTERNAL_PROOF", !setenv, !use_pty`,
		"%devopsy-projects ALL=(deploy : devopsy-door) NOPASSWD: DEVOPSY_DOOR",
		"Cmnd_Alias DEVOPSY_DOOR_READ = /opt/bin/devopsy --door-read *",
		"Defaults!DEVOPSY_DOOR_READ env_reset, !env_keep, !setenv",
		"deploy ALL=(%devopsy-projects) NOPASSWD: DEVOPSY_DOOR_READ",
		"--authorized-keys",
		"sshd -T -C",
		"for f in /etc/cron.deny /etc/at.deny; do",
		`rm -f "/var/lib/systemd/linger/$user"`,
		// No user manager, and a login shell that reads nothing of the home.
		`ln -sfn /dev/null "/etc/systemd/system/user@$uid.service"`,
		"--shell " + DoorShell + " ",
		"usermod -s " + DoorShell + ` "$user"`,
		"Match Group devopsy-projects",
		"AuthorizedKeysFile none",
		"AuthorizedKeysCommandUser deploy",
		"visudo -cqf",
		"sshd -t",
		// No subordinate ids, for a user made here or one that was there; its uid and its
		// group's gid the one id the deploy user gave it, never one useradd picks.
		`groupadd -g "$id" "$user"`,
		`useradd -K SUB_UID_COUNT=0 -K SUB_GID_COUNT=0 -u "$id" -g "$id" `,
		"for f in /etc/subuid /etc/subgid; do",
		// The door's entrance for a project user, never over a real docker.
		"piece_link '/opt/bin/devopsy' /usr/local/bin/docker",
		"/usr/local/bin/docker is a real docker",
		// sshd takes the drop-in at a reboot, which empties /run (hostRestartFlag).
		"restart_flag /run/devopsy-door-reboot\n", hostRestartFlag,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("no %q", want)
		}
	}
	// Each check comes before what it protects: who is in the group and whose the user and
	// the tree are before anything lands, each piece's own check inside put, sshd's reading
	// of the user before its cron ban and its home, and the user's config written as that
	// user, only for one made here.
	last := -1
	for _, step := range []string{
		"sshd would ignore its own keys", "is there already, and no project user", "is there already, and not $1's",
		"is a real docker", "piece /etc/sudoers.d/devopsy-projects 440 'visudo -cqf \"$1\"'", "piece /usr/local/libexec/devopsy-authorized-keys 755 'sh -n \"$1\"'",
		"if piece /etc/ssh/sshd_config.d/devopsy.conf 644 true", "if ! sshd -t; then", "put back as it was", "no id given for $user", "groupadd -g", "useradd ", "sshd -T -C", "/etc/cron.deny",
		`if [ -n "$made" ] && [ -n "$root" ]; then`, `runuser -u "$user" -- sh -c`,
	} {
		i := strings.Index(s, step)
		if i < last {
			t.Errorf("%q comes too early, or is not there (%d, after %d)", step, i, last)
		}
		last = max(last, i)
	}
}

// The restart flag marks what waits for a restart, empty or holding what it is given, and
// raises the system's flag with devopsy in its .pkgs once, keeping the packages there.
func TestHostRestartFlag(t *testing.T) {
	t.Parallel()
	if out, err := exec.Command("sh", "-n", "-c", hostRestartFlag).CombinedOutput(); err != nil {
		t.Fatalf("sh -n: %v\n%s", err, out)
	}
	host := t.TempDir()
	if err := os.Mkdir(filepath.Join(host, "run"), 0o755); err != nil {
		t.Fatal(err)
	}
	pkgs := filepath.Join(host, RebootRequired+".pkgs")
	if err := os.WriteFile(pkgs, []byte("linux-image-amd64\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := exec.Command("sh", "-c", "set -eu\n"+hostRestartFlag+`restart_flag /run/door-mark
restart_flag /run/docker-mark "$1"
restart_flag /run/docker-mark "$1"`, "sh", "id-1")
	c.Env = append(os.Environ(), "host_root="+host)
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for file, want := range map[string]string{
		"/run/door-mark": "", "/run/docker-mark": "id-1\n", RebootRequired: "", RebootRequired + ".pkgs": "linux-image-amd64\ndevopsy\n",
	} {
		if data, err := os.ReadFile(filepath.Join(host, file)); err != nil || string(data) != want {
			t.Errorf("%s holds %q (%v), want %q", file, data, err, want)
		}
	}
}

// A door piece add writes again, a file or a link that was there otherwise, is said on stdout
// with its path, for add to tell what differed from this devopsy's; one it makes, or leaves as it
// is, says nothing.
func TestDoorPieceSaysWhatItUpdated(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	f, l := filepath.Join(dir, "rule"), filepath.Join(dir, "link")
	run := func(call string, args ...string) string {
		t.Helper()
		out, err := exec.Command("sh", append([]string{"-c", "set -eu\n" + hostPut + doorPieceSh + call, "sh"}, args...)...).CombinedOutput()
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
		{"a file made", file, []string{f, "one\n"}, ""},
		{"a file the same", file, []string{f, "one\n"}, ""},
		{"a file written again", file, []string{f, "two\n"}, DoorUpdatedPrefix + f + "\n"},
		{"a link made", link, []string{"/opt/a", l}, ""},
		{"a link the same", link, []string{"/opt/a", l}, ""},
		{"a link to another", link, []string{"/opt/b", l}, DoorUpdatedPrefix + l + "\n"},
	} {
		if got := run(c.call, c.args...); got != c.want {
			t.Errorf("%s: said %q, want %q", c.what, got, c.want)
		}
	}
	if data, _ := os.ReadFile(f); string(data) != "two\n" {
		t.Errorf("the file holds %q", data)
	}
	if target, _ := os.Readlink(l); target != "/opt/b" {
		t.Errorf("the link names %q", target)
	}
}

// --server-info's root read of the door's pieces tells each one the host has otherwise than
// this devopsy writes it, a missing one included, and none that is the same, a file's text
// through a link (put leaves a link with the same text) as well.
func TestDoorPiecesStale(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	at := func(name string) string { return filepath.Join(dir, name) }
	pieces := []DoorPiece{
		{Path: at("same"), Text: "rule\n"},
		{Path: at("other"), Text: "rule\n"},
		{Path: at("missing"), Text: "rule\n"},
		{Path: at("through-link"), Text: "rule\n"},
		{Path: at("link-same"), Link: "/opt/devopsy"},
		{Path: at("link-other"), Link: "/opt/devopsy"},
		{Path: at("link-missing"), Link: "/opt/devopsy"},
		{Path: at("link-a-file"), Link: "/opt/devopsy"},
	}
	for name, text := range map[string]string{"same": "rule\n", "other": "old rule\n", "real": "rule\n", "link-a-file": "x"} {
		if err := os.WriteFile(at(name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{"through-link": at("real"), "link-same": "/opt/devopsy", "link-other": "/usr/bin/devopsy"} {
		if err := os.Symlink(target, at(link)); err != nil {
			t.Fatal(err)
		}
	}
	out, err := exec.Command("sh", append([]string{"-c", DoorPiecesRead, "sh"}, DoorPiecesArgs(pieces)...)...).Output()
	if err != nil {
		t.Fatalf("the read: %v", err)
	}
	stale, err := DoorPiecesStale(pieces, string(out))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{at("other"), at("missing"), at("link-other"), at("link-missing"), at("link-a-file")}
	if !slices.Equal(stale, want) {
		t.Errorf("stale %v, want %v", stale, want)
	}
	// A read cut short is no judgment.
	if _, err := DoorPiecesStale(pieces, "none\n"); err == nil {
		t.Error("a read of one line for eight pieces passed")
	}
}

// Every door piece --server-info compares is one add's host script writes, and through piece
// or piece_link, so a piece added to one list is in the other.
func TestDoorPiecesAreWhatAddWrites(t *testing.T) {
	t.Parallel()
	s := DoorHostScript("deploy", "/opt/bin/devopsy")
	for _, p := range DoorPieces("deploy", "/opt/bin/devopsy") {
		call := "piece " + p.Path + " "
		if p.Link != "" {
			call = "piece_link '" + p.Link + "' " + p.Path + "\n"
		}
		if !strings.Contains(s, call) {
			t.Errorf("add writes no %s as %q", p.Path, call)
		}
	}
	if n := len(regexp.MustCompile(`(?m)^(if )?piece(_link)? `).FindAllString(s, -1)); n != len(DoorPieces("deploy", "/opt/bin/devopsy")) {
		t.Errorf("add writes %d pieces, %d compared", n, len(DoorPieces("deploy", "/opt/bin/devopsy")))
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
	// A link with the same text is left as it is, the file it names keeping its mode: a file
	// devopsy may not own.
	target := filepath.Join(t.TempDir(), "named")
	write(t, target, "rule two\n")
	if err := os.Chmod(target, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	c := exec.Command("sh", "-c", "set -eu\n"+hostPut+`put "$1" 640 true "$2"`, "sh", link, "rule two\n")
	if out, _ := c.CombinedOutput(); c.ProcessState.ExitCode() != 1 {
		t.Errorf("a link to the same text (%d): %s", c.ProcessState.ExitCode(), out)
	}
	if fi, err := os.Stat(target); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("the linked file's mode: %v (%v)", fi.Mode(), err)
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the link replaced: %v (%v)", fi.Mode(), err)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	// keep: leaves the mode its admin gave it.
	if err := os.Chmod(f, 0o600); err != nil {
		t.Fatal(err)
	}
	c = exec.Command("sh", "-c", "set -eu\n"+hostPut+`put "$1" keep:640 true "$2"`, "sh", f, "rule two\n")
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
// silent.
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

// --project-users add asks a reboot for the sshd drop-in only when sshd has a new text to
// take: a drop-in with devopsy's text in another mode (a hardening script's 600 on
// sshd_config.d) changes nothing sshd reads, so its mode is put back with no reboot marker,
// no restart flag and no word that project users wait for a reboot. The script's own lines
// for the drop-in run here, its paths moved into a directory.
func TestDoorHostScriptAsksNoRebootForADropInsMode(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := DoorHostScript("deploy", "/opt/bin/devopsy")
	from, to := strings.Index(s, "old=$(cat "+DoorSSHDropIn), strings.Index(s, "made=\n")
	if from < 0 || to < from {
		t.Fatalf("the drop-in's lines not found in the host script:\n%s", s)
	}
	dropIn := filepath.Join(dir, "devopsy.conf")
	lines := strings.ReplaceAll(s[from:to], DoorSSHDropIn, dropIn)
	write(t, filepath.Join(dir, "bin", "sshd"), "#!/bin/sh\nexit 0\n")
	if err := os.Chmod(filepath.Join(dir, "bin", "sshd"), 0o755); err != nil {
		t.Fatal(err)
	}
	run := func() string {
		t.Helper()
		cmd := exec.Command("sh", "-c", "set -eu\n"+hostPut+doorPieceSh+"restart_flag() { echo \"flagged $1\"; }\n"+lines)
		cmd.Env = []string{"PATH=" + filepath.Join(dir, "bin") + ":/usr/bin:/bin"}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return string(out)
	}
	// The control: a drop-in not there is put, and a reboot asked.
	if out := run(); !strings.Contains(out, "reboot") || !strings.Contains(out, "flagged "+DoorRebootMarker) {
		t.Fatalf("a new drop-in asked no reboot:\n%s", out)
	}
	if out := run(); out != "" {
		t.Fatalf("the same drop-in again:\n%s", out)
	}
	if err := os.Chmod(dropIn, 0o600); err != nil {
		t.Fatal(err)
	}
	if out := run(); out != "" {
		t.Errorf("the drop-in's text as devopsy's, its mode 600: a reboot asked for nothing:\n%s", out)
	}
}

// Each piece --project-users add's host step puts ends the step when it cannot be written (a
// full disk, a read-only file system), as each is called: put's exit 5 goes through its
// `|| :` and its if, never read as the same text, so no step after it runs on a piece missing.
func TestDoorHostScriptStopsAtAPieceNotWritten(t *testing.T) {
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
	script := DoorHostScript("deploy", "/opt/bin/devopsy")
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
		if target == `"$@"` {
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
		c := exec.Command("sh", "-c", "set -eu\n"+hostPut+doorPieceSh+piece+"\necho after", "sh", f)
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
	script := DoorHostScript("deploy", "/opt/bin/devopsy")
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
