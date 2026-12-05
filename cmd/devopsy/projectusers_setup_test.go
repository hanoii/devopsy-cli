package main

import (
	"encoding/json"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/howto"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/setup"
)

// doorSetupServer is setupServer with what --project-users setup needs beside it: its release
// root, as --server-setup makes it, the door's tools (sudo, visudo, setfacl, fakes), sshd, and
// the space it sets, a path of the test's.
func doorSetupServer(t *testing.T) (s *syncSetup, host, space string) {
	t.Helper()
	s, host = setupServer(t)
	if err := os.Mkdir(s.root, 0o755); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(filepath.Dir(s.root), "bin")
	for _, tool := range []string{"sudo", "visudo", "setfacl"} {
		write(t, filepath.Join(bin, tool), "#!/bin/sh\nexit 0\n", 0o755)
	}
	// The host's sshd checks every config and names no pid file: no sshd listens to reload.
	write(t, filepath.Join(host, "usr", "sbin", "sshd"), "#!/bin/sh\nexit 0\n", 0o755)
	return s, host, filepath.Join(filepath.Dir(s.root), "door")
}

// configFile is the deploy user's config of a syncSetup's server.
func configFile(s *syncSetup) string {
	return filepath.Join(filepath.Dir(s.root), "home", remote.ConfigFile)
}

// --project-users setup --yes on a new server, in two sessions: the space made and bound on
// itself with nosuid and nodev by a mount unit of devopsy's, Docker's mounts drop-in naming it
// beside the release root, /proc hidden by devopsy-proc.service with the group's number, the
// deploy user in the group (from its next login, said), the door's pieces on the host (its
// groups, files and links, no reload of an sshd that does not listen), and door: space:
// appended to the config as text, a config that is a link written at the file it names, the
// link kept. A second run changes nothing and opens no second session.
func TestProjectUsersSetupYes(t *testing.T) {
	t.Parallel()
	s, host, space := doorSetupServer(t)
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	before := readString(configFile(s))
	real := filepath.Join(filepath.Dir(s.root), "dotfiles", "config.yaml")
	write(t, real, before, 0o640)
	if err := os.Remove(configFile(s)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, configFile(s)); err != nil {
		t.Fatal(err)
	}
	out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes")
	unit := setup.SpaceUnit(space)
	for _, want := range []string{
		space + ", where devopsy keeps project users' data, does not exist: devopsy makes it, owned by the deploy user, mode 755\n",
		space + " has no mount with nosuid and nodev: devopsy bind-mounts it on itself with both, now and at every boot\n",
		unit + " does not exist yet\n",
		setup.MountsDropIn + " does not exist yet\n",
		"/proc shows each user's processes to every other user: devopsy hides them, now and at every boot\n",
		"the group devopsy-proc does not exist: devopsy makes it, the group that sees every process, with the deploy user in it\n",
		configFile(s) + " does not name the project users' directory: devopsy adds the two lines below\n",
		"devopsy: this adds to " + configFile(s) + ":\ndevopsy: | door:\ndevopsy: |   space: " + space + "\n",
		"devopsy: once hidden, each user sees only its own processes; the deploy user and members of devopsy-proc see all\n" +
			"devopsy: | a tool running as another user that reads /proc (a monitoring agent) sees only its own processes until it is put in devopsy-proc\n",
		"devopsy: made the project users' directory " + space + "\n",
		"devopsy: wrote " + unit + "\n",
		"devopsy: wrote " + setup.MountsDropIn + "\n",
		"devopsy: made the group devopsy-proc\n",
		"devopsy: added " + me.Username + " to devopsy-proc\n",
		"devopsy: wrote " + setup.ProcUnit + "\n",
		"devopsy: bind-mounted " + space + " on itself with nosuid and nodev\n",
		"devopsy: hid each user's processes from the others; members of devopsy-proc see all\n",
		"devopsy: made the group " + remote.DoorGroup + "\ndevopsy: made the group " + remote.DoorRunGroup + "\n",
		"devopsy: wrote " + remote.DoorSudoers + "\n", "devopsy: wrote " + remote.DoorKeysCommand + "\n",
		"devopsy: wrote " + remote.DoorSSHDropIn + "\n", "devopsy: wrote " + remote.DoorDockerLink + "\n", "devopsy: wrote " + remote.DoorShell + "\n",
		"devopsy: added the project users' directory to " + configFile(s) + "\n",
		"devopsy: Docker now waits for the release root's filesystem and the project users' directory before it starts\n",
		"devopsy: " + me.Username + " sees every process from its next login\ndevopsy: | a session open now, a shared SSH connection's included, sees only its own processes until it is opened again\n",
		"devopsy: this server is ready for project users\ndevopsy: | add each project's user with --project-users add and the project's name\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q (%d):\n%s", want, code, out)
		}
	}
	if code != 0 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	if strings.Contains(out, "reload") {
		t.Errorf("an sshd that does not listen reloaded:\n%s", out)
	}
	self, err := filepath.EvalSymlinks(binary)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range remote.DoorPieces(me.Username, self) {
		if p.Text != "" && readString(filepath.Join(host, p.Path)) != p.Text {
			t.Errorf("%s on the host:\n%s", p.Path, readString(filepath.Join(host, p.Path)))
		}
		if l, _ := os.Readlink(filepath.Join(host, p.Path)); p.Link != "" && l != p.Link {
			t.Errorf("%s on the host names %q, want %q", p.Path, l, p.Link)
		}
	}
	if got := readString(configFile(s)); got != before+"door:\n  space: "+space+"\n" {
		t.Errorf("the config:\n%s", got)
	}
	if fi, err := os.Lstat(configFile(s)); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the config is no link now: %v", err)
	}
	if fi, _ := os.Stat(real); fi.Mode().Perm() != 0o640 {
		t.Errorf("the config's mode: %v", fi.Mode())
	}
	if readString(filepath.Join(host, unit)) != setup.SpaceUnitText(space) {
		t.Errorf("the space's unit:\n%s", readString(filepath.Join(host, unit)))
	}
	gid := strings.Split(strings.TrimSpace(readString(filepath.Join(host, "etc", "group"))), ":")[2]
	if readString(filepath.Join(host, setup.ProcUnit)) != setup.ProcUnitText(gid) || fileExists(filepath.Join(host, setup.PolkitDropIn)) {
		t.Errorf("/proc's unit (gid %s):\n%s", gid, readString(filepath.Join(host, setup.ProcUnit)))
	}
	if want, _ := mountsDropInWant(setupHost{root: host}, s.root, space, false); readString(filepath.Join(host, setup.MountsDropIn)) != want || !strings.Contains(want, " "+space+"\n") {
		t.Errorf("the drop-in:\n%s", readString(filepath.Join(host, setup.MountsDropIn)))
	}
	// --server-setup wants the same drop-in, from the config's door: space:.
	if out, _ := s.run(nil, remote.ServerSetupFlag, "facts"); strings.Contains(out, `"item":"mounts drop-in","path":"`+setup.MountsDropIn+`","in_sync":false`) {
		t.Errorf("--server-setup disagrees on the drop-in:\n%s", out)
	}
	s.logs()
	out, code = s.run(nil, "@devopsy@one:", "--project-users", "setup", "--yes")
	if _, sessions := s.logs(); code != 0 || !strings.Contains(out, "nothing to change: devopsy@one is ready for project users") || strings.Count(sessions, "\n") != 1 {
		t.Errorf("a second run (%d):\n%s\nsessions:\n%s", code, out, sessions)
	}
}

// Without a terminal and without --yes, --project-users setup asks nothing and changes nothing,
// naming --yes with the directory as typed; asked as a project user, it names the deploy user's
// address instead; a directory named by a relative path is a usage error that says it must be
// absolute, nothing asked of the server.
func TestProjectUsersSetupAsks(t *testing.T) {
	t.Parallel()
	s, host, space := doorSetupServer(t)
	before := readString(configFile(s))
	if out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", "door", "--yes"); code != 2 ||
		!strings.HasPrefix(out, "devopsy: error: --project-users setup takes no door\ndevopsy: | usage: devopsy @devopsy@one: --project-users ") || !strings.HasSuffix(out, "\ndevopsy: | the directory must be an absolute path\n") {
		t.Errorf("a relative directory (%d):\n%s", code, out)
	}
	out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space)
	if code != 1 || !strings.Contains(out, "--project-users setup "+space+" asks first, and there is no terminal to ask at") ||
		!strings.Contains(out, "$ devopsy @devopsy@one: --project-users setup "+space+" --yes") || fileExists(space) || readString(configFile(s)) != before {
		t.Errorf("no terminal (%d):\n%s", code, out)
	}
	out, code = s.run([]string{"FAKE_PROJECT_HOST=one"}, "@devopsy@one:", "--project-users", "setup", "--yes")
	if code != 1 || !strings.Contains(out, "devopsy is a project user, and project users are the server's deploy user's") || !strings.Contains(out, "@one: --project-users setup") {
		t.Errorf("as a project user (%d):\n%s", code, out)
	}
	if entries, _ := os.ReadDir(filepath.Join(host, "etc")); len(entries) > 0 {
		t.Errorf("the host changed: %v", entries)
	}
}

// --project-users setup refuses before anything changes what --project-users add would refuse
// on: a server without sudo, visudo or setfacl, naming the packages and the project-users topic,
// Docker below its floor, and a release root --server-setup has not made the deploy user's,
// naming --server-setup on the address as typed (a setup half done by a missing package is a
// state nobody chose); so the server it calls ready, its release root made, is one add goes on.
func TestProjectUsersSetupRefusesWithoutWhatAddNeeds(t *testing.T) {
	t.Parallel()
	s, host, space := doorSetupServer(t)
	bin := filepath.Join(filepath.Dir(s.root), "bin")
	before := readString(configFile(s))
	unchanged := func() bool {
		entries, _ := os.ReadDir(filepath.Join(host, "etc"))
		return len(entries) == 0 && !fileExists(space) && readString(configFile(s)) == before
	}
	out, code := s.run([]string{"PATH=" + pathWithout(t, bin, "sudo")}, "@devopsy@one:", "--project-users", "setup", space, "--yes")
	if code != 1 || !strings.Contains(out, "devopsy: error: tools: no sudo in PATH, which project users need\ndevopsy: | to fix it:\ndevopsy: | install sudo and acl with the system's packages; this prints the steps:\ndevopsy: | $ "+howto.Command(howto.ProjectUsers)+"\n") ||
		!strings.Contains(out, "devopsy: devopsy left the project users' directory, Docker's wait at boot for that directory, process hiding, the door on the host and door: space: in the config as they are\n") || !unchanged() {
		t.Errorf("no sudo (%d):\n%s", code, out)
	}
	out, code = s.run([]string{"FAKE_BUILDX_VERSION=0.29.1"}, "@devopsy@one:", "--project-users", "setup", space, "--yes")
	if code != 1 || !strings.Contains(out, "devopsy: error: Docker: buildx here is 0.29.1, and devopsy needs 0.33.0 or later\n") || !unchanged() {
		t.Errorf("an old buildx (%d):\n%s", code, out)
	}
	if err := os.Remove(s.root); err != nil {
		t.Fatal(err)
	}
	out, code = s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes")
	if code != 1 || !strings.Contains(out, "devopsy: error: release root: the release root "+s.root+" is missing\ndevopsy: | to fix it:\ndevopsy: | set the server up:\ndevopsy: | $ devopsy @devopsy@one: --server-setup\n") ||
		strings.Contains(out, "ready for project users") || !unchanged() {
		t.Errorf("no release root (%d):\n%s", code, out)
	}
	if out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", "--yes"); code != 1 || strings.Contains(out, "ready for project users") {
		t.Errorf("a second run, no release root (%d):\n%s", code, out)
	}
	if err := os.Mkdir(s.root, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes"); code != 0 || !strings.Contains(out, "devopsy: this server is ready for project users\n") {
		t.Fatalf("the setup (%d):\n%s", code, out)
	}
	if add, _ := s.run(nil, "@devopsy@one:", "--project-users", "add", "shop"); strings.Contains(add, "the release root") {
		t.Errorf("add refuses for the release root after the setup said ready:\n%s", add)
	}
}

// A space and a /proc set up another way (an fstab line by hand: the mounts say it) are in
// sync, whoever made them: nothing of devopsy's goes beside them, its drop-in aside, which names
// the space so Docker waits for it, a drop-in of devopsy's without the space said as just that.
func TestProjectUsersSetupLeavesWhatIsSetByHand(t *testing.T) {
	t.Parallel()
	s, host, space := doorSetupServer(t)
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(space, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(host, "etc", "group"), "proc-seers:x:990:"+me.Username+"\n", 0o644)
	write(t, filepath.Join(host, procMounts), "proc /proc proc rw,nosuid,nodev,noexec,relatime,gid=990,hidepid=invisible 0 0\n"+space+" "+space+" ext4 rw,nosuid,nodev,relatime 0 0\n", 0o644)
	setupConfig(t, s, "door:\n  space: "+space+"\n")
	// The drop-in as --server-setup writes it without the space: what differs is said as it is.
	bare, _ := mountsDropInWant(setupHost{root: host}, s.root, "", false)
	write(t, filepath.Join(host, setup.MountsDropIn), bare, 0o644)
	config := readString(configFile(s))
	out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", "--yes")
	if code != 0 || !strings.Contains(out, space+", where devopsy keeps project users' data, is on a mount with nosuid and nodev") ||
		!strings.Contains(out, "Docker does not wait for the project users' directory at boot yet: devopsy adds it to "+setup.MountsDropIn+"\n") ||
		!strings.Contains(out, "/proc hides each user's processes from the others (hidepid=invisible, gid=990), set up outside devopsy and left as it is") ||
		!strings.Contains(out, "devopsy: wrote "+setup.MountsDropIn+"\n") || strings.Contains(out, "mounted") || strings.Contains(out, "hid each") {
		t.Errorf("set by hand (%d):\n%s", code, out)
	}
	if fileExists(filepath.Join(host, setup.SpaceUnit(space))) || fileExists(filepath.Join(host, setup.ProcUnit)) || readString(configFile(s)) != config {
		t.Error("devopsy's units, or a config line, beside what was set by hand")
	}
	// /proc hiding for a group the deploy user is not in: refused, nothing put for it.
	write(t, filepath.Join(host, "etc", "group"), "proc-seers:x:990:\n", 0o644)
	out, code = s.run(nil, "@devopsy@one:", "--project-users", "setup", "--yes")
	if code != 1 || !strings.Contains(out, "devopsy: error: processes: /proc hides other users' processes (hidepid=invisible, gid=990), and the deploy user is not in that group\n") ||
		!strings.Contains(out, "put "+me.Username+" in the group proc-seers, as root") || fileExists(filepath.Join(host, setup.ProcUnit)) || strings.Contains(out, "left as it is") {
		t.Errorf("another group (%d):\n%s", code, out)
	}
}

// The space and the config refuse what devopsy does not change: a door: with no space: (the
// line to add named), a directory other than the config's (a space is moved by hand), a space
// that is a link or under a directory another user may write (either could be swapped for a link
// to a system directory between the facts and the root run), and a config whose YAML ends
// before its last line (the two lines to add by hand named); each stops the space's steps
// alone, /proc set up beside it. A refusal of the directory door: space: names says what to
// change of it, or to move it by hand and name the new path there, never to name another,
// which is refused while the config names it; and a refused space is said on the mount it is
// on, as the host's mounts show it.
func TestProjectUsersSetupRefusesTheSpace(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		prepare func(t *testing.T, s *syncSetup, space string)
		// mounts is the host's /proc/mounts, "" for none; not what is never said.
		want, mounts, not string
	}{
		"door: with no space:": {func(t *testing.T, s *syncSetup, space string) { setupConfig(t, s, "door:\n  vets: []\n") },
			`has door: but no space: under it` + "\ndevopsy: | to fix it:\ndevopsy: | add \"space: %s\" under its door:, indented, then run it again\n", "", ""},
		"another space": {func(t *testing.T, s *syncSetup, space string) { setupConfig(t, s, "door:\n  space: /srv/elsewhere\n") },
			"project users' directory: " + "%C names /srv/elsewhere as the project users' directory (door: space:), not %s\ndevopsy: | to fix it:\ndevopsy: | leave the directory out to set up /srv/elsewhere, since devopsy never moves it\n", "", ""},
		"a link for a space": {func(t *testing.T, s *syncSetup, space string) {
			if err := os.Symlink(t.TempDir(), space); err != nil {
				t.Fatal(err)
			}
		}, "project users' directory: %s is a symbolic link, and devopsy acts as root only on a path no other user can change\ndevopsy: | to fix it:\ndevopsy: | name a directory whose every parent is root's or the deploy user's, writable by no one else, and none of them a link\n", "", ""},
		"a link the config names": {func(t *testing.T, s *syncSetup, space string) {
			if err := os.Symlink(t.TempDir(), space); err != nil {
				t.Fatal(err)
			}
			setupConfig(t, s, "door:\n  space: "+space+"\n")
		}, "project users' directory: %s is a symbolic link, and devopsy acts as root only on a path no other user can change\ndevopsy: | to fix it:\n" +
			"devopsy: | make every part of its path a directory, none of them a link, each above it root's or the deploy user's and writable by no one else, or move it by hand to such a path and set door: space: in %C to that path\n", "", "name a directory"},
		"a parent others may write on a guarded mount": {func(t *testing.T, s *syncSetup, space string) {
			if err := os.Chmod(filepath.Dir(space), 0o777); err != nil {
				t.Fatal(err)
			}
		}, "project users' directory: %s is under %P, which other users can write, and devopsy acts as root only on a path no other user can change",
			"/dev/vda1 / ext4 rw,relatime 0 0\n/dev/vdb %P ext4 rw,nosuid,nodev,relatime 0 0\n", "has no mount with nosuid and nodev"},
		"a config read before its end": {func(t *testing.T, s *syncSetup, space string) {
			write(t, configFile(s), "{releases: {root: "+s.root+"}}\n", 0o644)
		},
			"config: devopsy cannot add the project users' directory to %C, since lines added at its end would not be read as part of its settings\ndevopsy: | to fix it:\ndevopsy: | add these two lines to its settings by hand, then run it again:\ndevopsy: | door:\ndevopsy: |   space: %s\n", "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, host, space := doorSetupServer(t)
			c.prepare(t, s, space)
			r := strings.NewReplacer("%s", space, "%P", filepath.Dir(space), "%C", configFile(s))
			if c.mounts != "" {
				write(t, filepath.Join(host, procMounts), r.Replace(c.mounts), 0o644)
			}
			config := readString(configFile(s))
			out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes")
			want := r.Replace(c.want)
			if code != 1 || !strings.Contains(out, want) || c.not != "" && strings.Contains(out, c.not) || fileExists(filepath.Join(host, setup.SpaceUnit(space))) || readString(configFile(s)) != config ||
				!strings.Contains(out, "devopsy: devopsy left the project users' directory") || !strings.Contains(out, "Docker's wait at boot for that directory") ||
				!fileExists(filepath.Join(host, setup.ProcUnit)) {
				t.Errorf("(%d), want %q:\n%s", code, want, out)
			}
		})
	}
}

// Each item's state from the server's facts: a fresh server misses all of them; the facts'
// JSON carries what the operator words.
func TestProjectUsersSetupFacts(t *testing.T) {
	t.Parallel()
	s, host, space := doorSetupServer(t)
	write(t, filepath.Join(host, "polkit"), "loaded\n", 0o644)
	out, code := s.run(nil, remote.ProjectUsersFlag, "setup", "facts", space)
	var f setup.DoorFacts
	if err := json.Unmarshal([]byte(out[strings.Index(out, "{"):]), &f); err != nil || code != 0 {
		t.Fatalf("facts (%d, %v):\n%s", code, err, out)
	}
	if f.Space != space || f.SpaceAction != setup.RootMake || f.Guarded || f.Config != setup.DoorConfigLines(space) || len(f.Refusals) != 0 ||
		f.Processes.HidePID != "" || f.Processes.Group != "" || !f.Processes.Polkit {
		t.Errorf("a fresh server's facts: %+v", f)
	}
	for _, step := range setup.DoorSteps {
		if !f.Changes(step) || !f.Goes(step) {
			t.Errorf("%s: changes %v, goes %v", step, f.Changes(step), f.Goes(step))
		}
	}
	// With polkit, its drop-in is one of devopsy's files.
	if !strings.Contains(out, setup.PolkitDropIn) {
		t.Errorf("no polkit drop-in:\n%s", out)
	}
}

// The mount a path is on, from a /proc/mounts text: the last listed of the longest mount point
// holding it, its options read, a mount point's escapes read back (\040 a space); /proc's
// hidepid and gid= from the same reading.
func TestMountOf(t *testing.T) {
	t.Parallel()
	mounts := "/dev/vda1 / ext4 rw,relatime 0 0\n" +
		"/dev/vdb /srv ext4 rw,relatime 0 0\n" +
		"/dev/vdb /srv/door ext4 rw,relatime 0 0\n" +
		"/dev/vdb /srv/door ext4 rw,nosuid,nodev,relatime 0 0\n" +
		"/dev/vdc /srv/my\\040disk xfs rw,nosuid 0 0\n" +
		"proc /proc proc rw,nosuid,nodev,noexec,relatime,gid=990,hidepid=invisible 0 0\n"
	ms := parseMounts(mounts)
	for p, want := range map[string]string{"/srv/door": "/srv/door", "/srv/door/mnt/x": "/srv/door", "/srv/doors": "/srv", "/var/lib": "/", "/srv/my disk/a": "/srv/my disk"} {
		if m, ok := mountOf(ms, p); !ok || m.point != want {
			t.Errorf("%s: on %q (%v), want %s", p, m.point, ok, want)
		}
	}
	m, _ := mountOf(ms, "/srv/door")
	if _, nosuid := m.opt("nosuid"); !nosuid {
		t.Error("the last mount on /srv/door is the one a path there reaches")
	}
	if p, ok := procMount(mounts); !ok || procHidePID(mounts) != "invisible" {
		t.Errorf("/proc: %v, %q", ok, procHidePID(mounts))
	} else if gid, _ := p.opt("gid"); gid != "990" {
		t.Errorf("/proc's gid: %q", gid)
	}
}

// A space whose mount went (its unit stopped, a boot where it failed) while it holds the door's
// files is mounted again, never refused for its files: the unit binds the directory on itself,
// which hides nothing, and the door names --project-users setup as the fix for an unguarded
// space.
func TestProjectUsersSetupMountsItsSpaceAgain(t *testing.T) {
	t.Parallel()
	s, host, space := doorSetupServer(t)
	if out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes"); code != 0 {
		t.Fatalf("the first setup (%d):\n%s", code, out)
	}
	// The door in use, then its mount gone: /proc's line alone is left.
	write(t, filepath.Join(space, "refused.log"), "x\n", 0o644)
	var kept []string
	for _, l := range strings.Split(readString(filepath.Join(host, procMounts)), "\n") {
		if l != "" && !strings.Contains(l, " "+space+" ") {
			kept = append(kept, l)
		}
	}
	write(t, filepath.Join(host, procMounts), strings.Join(kept, "\n")+"\n", 0o644)
	out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", "--yes")
	if code != 0 || !strings.Contains(out, "devopsy: bind-mounted "+space+" on itself with nosuid and nodev\n") || strings.Contains(out, "holds files") {
		t.Errorf("the space's mount gone (%d):\n%s", code, out)
	}
	// Its unit's link gone while the space is mounted: enabled again, said as just that, no mount
	// said made.
	if err := os.Remove(filepath.Join(host, setup.SpaceUnitLink(space))); err != nil {
		t.Fatal(err)
	}
	out, code = s.run(nil, "@devopsy@one:", "--project-users", "setup", "--yes")
	if code != 0 || strings.Contains(out, "bind-mounted "+space) || !strings.Contains(out, "devopsy: every boot now bind-mounts "+space+" on itself with nosuid and nodev; its mount there now is left as it is\n") {
		t.Errorf("the unit's link gone, the space mounted (%d):\n%s", code, out)
	}
}

// --project-users setup has a listening sshd read the door's drop-in, said before it asks: a
// reload of its service, found by the pid in its pid file, said with the unit, once the
// drop-in is written; again for a drop-in in sync that sshd has not read since it changed; a
// reload systemd refuses is said once, as an error with its fix, and the server is not ready.
func TestProjectUsersSetupReloadsSSHD(t *testing.T) {
	t.Parallel()
	s, host, space := doorSetupServer(t)
	bin := filepath.Join(filepath.Dir(s.root), "bin")
	pid := filepath.Join(host, "run", "sshd.pid")
	write(t, filepath.Join(host, "usr", "sbin", "sshd"), "#!/bin/sh\n[ \"$1\" != -T ] || echo 'pidfile /run/sshd.pid'\n", 0o755)
	old := func() {
		write(t, pid, "4242\n", 0o644)
		// The sshd of the pid file runs.
		if err := os.MkdirAll(filepath.Join(filepath.Dir(filepath.Dir(pid)), "proc", "4242"), 0o755); err != nil {
			t.Fatal(err)
		}
		past := time.Now().Add(-time.Hour)
		if err := os.Chtimes(pid, past, past); err != nil {
			t.Fatal(err)
		}
	}
	old()
	// systemd's ssh.service runs that sshd; a reload has sshd write its pid file again, unless
	// the host's refuse file says systemd refuses it.
	write(t, filepath.Join(bin, "systemctl-real"), readString(filepath.Join(bin, "systemctl")), 0o755)
	write(t, filepath.Join(bin, "systemctl"), `#!/bin/sh
case "$*" in
  "show --type=service --state=active -p Id -p MainPID *") printf 'Id=cron.service\nMainPID=10\n\nId=ssh.service\nMainPID=4242\n' ;;
  "show -p ExecStart --value ssh.service") echo '{ path=/usr/sbin/sshd ; argv[]=/usr/sbin/sshd -D }' ;;
  "show -p MainPID --value ssh.service") echo 4242 ;;
  "reload ssh.service")
    [ ! -e `+remote.Quote(filepath.Join(host, "refuse"))+` ] || { echo "Job for ssh.service failed" >&2; exit 1; }
    touch -t 209901010000 `+remote.Quote(pid)+` ;;
  *) exec "$(dirname "$0")/systemctl-real" "$@" ;;
esac
`, 0o755)
	out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes")
	if code != 0 || !strings.Contains(out, "devopsy: devopsy reloads sshd through systemd once its drop-in is in place: open sessions stay\n") ||
		!strings.Contains(out, "devopsy: wrote "+remote.DoorSSHDropIn+"\n") || !strings.Contains(out, "devopsy: reloaded sshd (ssh.service), which now reads "+remote.DoorSSHDropIn+"\n") {
		t.Fatalf("a first setup (%d):\n%s", code, out)
	}
	// An sshd started again from an older config (a snapshot's): the drop-in in sync, sshd
	// behind it, and systemd refusing the reload.
	old()
	write(t, filepath.Join(host, "refuse"), "", 0o644)
	out, code = s.run(nil, "@devopsy@one:", "--project-users", "setup", "--yes")
	if code != 1 || !strings.Contains(out, "sshd has not read "+remote.DoorSSHDropIn+" since it changed: devopsy reloads it\n") || strings.Contains(out, "devopsy: wrote ") ||
		!strings.Contains(out, "Job for ssh.service failed\n") || !strings.Contains(out, "devopsy: error: systemd did not reload ssh.service, so sshd has not read "+remote.DoorSSHDropIn+"\n") ||
		strings.Count(out, "devopsy: error: ") != 2 || !strings.HasSuffix(out, "devopsy: error: this server is not ready for project users\n") || strings.Contains(out, "reloaded sshd") {
		t.Errorf("an sshd behind, its reload refused (%d):\n%s", code, out)
	}
}

// Each step goes by its own result: a /proc systemd cannot remount (the run's last step) fails
// the processes alone, and the space made and mounted is named in the config, so --server-setup
// wants the drop-in with the space as this run put it; a /proc left unhidden is never said to
// show the deploy user every process only from its next login, since every user still sees
// them.
func TestProjectUsersSetupNamesTheSpaceBesideAFailedProc(t *testing.T) {
	t.Parallel()
	s, _, space := doorSetupServer(t)
	bin := filepath.Join(filepath.Dir(s.root), "bin")
	write(t, filepath.Join(bin, "systemctl-real"), readString(filepath.Join(bin, "systemctl")), 0o755)
	write(t, filepath.Join(bin, "systemctl"), "#!/bin/sh\n[ \"$*\" != 'restart devopsy-proc.service' ] || exit 1\nexec \"$(dirname \"$0\")/systemctl-real\" \"$@\"\n", 0o755)
	out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes")
	if code != 1 || !strings.Contains(out, "devopsy: error: systemd did not remount /proc\n") || !strings.Contains(out, "devopsy: bind-mounted "+space+" on itself with nosuid and nodev\n") ||
		strings.Contains(out, " sees every process from its next login\n") {
		t.Fatalf("a /proc systemd does not remount (%d):\n%s", code, out)
	}
	if !strings.Contains(readString(configFile(s)), "door:\n  space: "+space+"\n") {
		t.Errorf("the space is mounted and no door: space: names it:\n%s\nconfig:\n%s", out, readString(configFile(s)))
	}
	if out, _ := s.run(nil, remote.ServerSetupFlag, "facts"); strings.Contains(out, `"item":"mounts drop-in","path":"`+setup.MountsDropIn+`","in_sync":false`) {
		t.Errorf("--server-setup would take the space out of the drop-in:\n%s", out)
	}
}

// A --project-users setup that exits 1 ends on an error, whatever made it fail: a /proc hidden
// another way with no gid= is refused with nothing of devopsy's to change, the directory beside
// it set up, and the run's last words say the server is not ready.
func TestProjectUsersSetupEndsOnAnError(t *testing.T) {
	t.Parallel()
	s, host, space := doorSetupServer(t)
	write(t, filepath.Join(host, procMounts), "proc /proc proc rw,nosuid,nodev,noexec,relatime,hidepid=invisible 0 0\n", 0o644)
	out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes")
	_, after, applied := strings.Cut(out, "devopsy: added the project users' directory to "+configFile(s)+"\n")
	if code != 1 || !applied || !strings.Contains(out, "devopsy: error: processes: /proc hides other users' processes (hidepid=invisible) with no gid=") {
		t.Fatalf("a /proc hidden with no gid= (%d):\n%s", code, out)
	}
	if !strings.HasSuffix(after, "devopsy: error: this server is not ready for project users\n") {
		t.Errorf("the run exits 1 and ends on no error:\n%s", out)
	}
}

// Each failure of an apply is said once: a root run that never ran (the util image's container
// failing to start) is said as that alone, nothing it was asked judged again as "did not hold",
// the config it left waiting said in the run's last words; a root run that does not run as the
// facts are read (the door's pieces') refuses every step, said once, nothing changed; a config
// that cannot be written is said as that alone, never again as a config that does not name the
// directory.
func TestProjectUsersSetupSaysEachFailureOnce(t *testing.T) {
	t.Parallel()
	s, host, space := doorSetupServer(t)
	out, code := s.run([]string{"FAKE_ROOT_RUN_FAILS=1"}, "@devopsy@one:", "--project-users", "setup", space, "--yes")
	if entries, _ := os.ReadDir(filepath.Join(host, "etc")); code != 1 || strings.Count(out, "devopsy: error: ") != 1 ||
		!strings.Contains(out, "devopsy: error: door's pieces: the door's pieces on the host could not be read: its run as root: exit status 125 the run failed\n") || len(entries) > 0 || fileExists(space) {
		t.Errorf("a root run that does not run as the facts are read (%d, %v):\n%s", code, entries, out)
	}
	out, code = s.run([]string{"FAKE_ROOT_RUN_FAILS=1", "FAKE_ROOT_RUN_FAILS_ON=" + setup.ProcUnit}, "@devopsy@one:", "--project-users", "setup", space, "--yes")
	if code != 1 || !strings.Contains(out, "devopsy: error: devopsy could not run its setup as root: ") || strings.Contains(out, "what was applied did not hold") || strings.Count(out, "devopsy: error: ") != 2 ||
		!strings.Contains(out, "devopsy: error: this server is not ready for project users\ndevopsy: | door: space: is not added to "+configFile(s)+" while the project users' directory is not set up\n") {
		t.Errorf("a root run that never ran (%d):\n%s", code, out)
	}
	s, _, space = doorSetupServer(t)
	// The config a link to a file in a directory no one may write: the write fails.
	shut := filepath.Join(filepath.Dir(s.root), "shut")
	write(t, filepath.Join(shut, "config.yaml"), readString(configFile(s)), 0o644)
	if err := os.Remove(configFile(s)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(shut, "config.yaml"), configFile(s)); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(shut, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(shut, 0o755) })
	out, code = s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes")
	if code != 1 || !strings.Contains(out, "devopsy: error: devopsy could not add the project users' directory to "+configFile(s)+": ") || strings.Contains(out, "what was applied did not hold") {
		t.Errorf("a config that cannot be written (%d):\n%s", code, out)
	}
}

// Docker's drop-in names the space only once its mount holds: a mount systemd refuses fails the
// space alone, leaves the drop-in as --server-setup wants it without the space (Docker would not
// start at the next boot on a mount that fails), keeps door: space: out of the config, and the
// processes are hidden all the same; the run's lines are said as they come, the failure among
// them in its place.
func TestProjectUsersSetupDropInWaitsForTheMount(t *testing.T) {
	t.Parallel()
	s, host, space := doorSetupServer(t)
	bin := filepath.Join(filepath.Dir(s.root), "bin")
	write(t, filepath.Join(bin, "systemctl-real"), readString(filepath.Join(bin, "systemctl")), 0o755)
	write(t, filepath.Join(bin, "systemctl"), "#!/bin/sh\ncase \"$*\" in enable*--now*.mount) exit 1 ;; esac\nexec \"$(dirname \"$0\")/systemctl-real\" \"$@\"\n", 0o755)
	before := readString(configFile(s))
	out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes")
	// Said in the order it happened, the mount's failure once, its drop-in no failure of its own.
	made, failed := strings.Index(out, "devopsy: made the project users' directory "+space+"\n"), strings.Index(out, "systemd did not mount "+space)
	if code != 1 || failed < 0 || made < 0 || made > failed || !strings.Contains(out, "devopsy: hid each") || strings.Contains(out, "Docker does not wait") ||
		strings.Count(out, "devopsy: error: ") != 2 || strings.Contains(out, "what was applied did not hold") ||
		!strings.HasSuffix(out, "devopsy: error: this server is not ready for project users\ndevopsy: | door: space: is not added to "+configFile(s)+" while the project users' directory is not set up\n") {
		t.Fatalf("a mount systemd refuses (%d):\n%s", code, out)
	}
	if got := readString(filepath.Join(host, setup.MountsDropIn)); strings.Contains(got, space) || !strings.Contains(got, "RequiresMountsFor="+s.root+"\n") {
		t.Errorf("the drop-in names a space not mounted:\n%s\n%s", got, out)
	}
	if readString(configFile(s)) != before {
		t.Errorf("door: space: added for a space not mounted:\n%s", readString(configFile(s)))
	}
	if out, _ := s.run(nil, remote.ServerSetupFlag, "facts"); strings.Contains(out, `"item":"mounts drop-in","path":"`+setup.MountsDropIn+`","in_sync":false`) {
		t.Errorf("--server-setup wants another drop-in:\n%s", out)
	}
}

// A space's path is one no other user can change only with no link in it and every parent
// root's or the deploy user's, writable by no one else but a sticky one holding the next part as
// theirs: a sticky directory others may write lets them make a part not there yet, as a link.
func TestSwappable(t *testing.T) {
	t.Parallel()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sticky := filepath.Join(dir, "sticky")
	if err := os.MkdirAll(filepath.Join(sticky, "mine"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(sticky, 0o777|os.ModeSticky); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]string{
		filepath.Join(sticky, "mine"):         "",
		filepath.Join(sticky, "mine", "door"): "",
		filepath.Join(sticky, "door"):         filepath.Join(sticky, "door") + " is under " + sticky + ", which other users can write",
		filepath.Join(dir, "new", "door"):     "",
	} {
		if got := swappable(p, os.Getuid()); got != want {
			t.Errorf("%s: %q, want %q", p, got, want)
		}
	}
}

// The mounts drop-in wants the door's space only where it is mounted with nosuid and nodev,
// and keeps it where devopsy's drop-in names it already and its mount is lost: the mount is
// the space's to say and put back (--project-users setup), and a want without it would have
// --server-info offer a --server-setup that leaves Docker not waiting for the space at boot.
func TestMountsDropInKeepsALostSpace(t *testing.T) {
	t.Parallel()
	host, root, space := t.TempDir(), t.TempDir(), t.TempDir()
	h := setupHost{root: host}
	write(t, filepath.Join(host, procMounts), "/dev/vda1 / ext4 rw,relatime 0 0\n", 0o644)
	bare, _ := setup.MountsDropInText(resolveRoot(root))
	with, _ := setup.MountsDropInText(resolveRoot(root), resolveRoot(space))
	if want, _ := mountsDropInWant(h, root, space, false); want != bare {
		t.Errorf("a space never mounted, wanted:\n%s", want)
	}
	write(t, filepath.Join(host, setup.MountsDropIn), with, 0o644)
	if want, _ := mountsDropInWant(h, root, space, false); want != with {
		t.Errorf("a space whose mount is lost, wanted:\n%s", want)
	}
}

// --project-users setup refuses the door's pieces over a real docker where the door's goes,
// which would put project users on the socket, nothing of them written, the other steps going
// on, and the run failing.
func TestProjectUsersSetupRefusesARealDocker(t *testing.T) {
	t.Parallel()
	s, host, space := doorSetupServer(t)
	write(t, filepath.Join(host, remote.DoorDockerLink), "#!/bin/sh\n", 0o755)
	out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes")
	if code != 1 || !strings.Contains(out, "devopsy: error: door's pieces: "+remote.DoorDockerLink+" is a real docker: project users would reach the socket through it\n") ||
		fileExists(filepath.Join(host, remote.DoorSudoers)) || !strings.Contains(out, "devopsy: made the project users' directory "+space+"\n") {
		t.Errorf("a real docker (%d):\n%s", code, out)
	}
}
