package main

import (
	"encoding/json"
	"os"
	"os/user"
	"path/filepath"
	"slices"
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
		"devopsy: this server is ready for project users\ndevopsy: | add each project's user, with the project's name in place of {project}:\ndevopsy: | $ devopsy @devopsy@one: --project-users add {project}\n",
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
	if code != 1 || !strings.Contains(out, "devopsy is a project user, and only the server's deploy user may manage the server's project users") || !strings.Contains(out, "@one: --project-users setup") {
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
	if code != 1 || !strings.Contains(out, "devopsy: error: release root: the release root "+s.root+" is missing\ndevopsy: | to fix it:\ndevopsy: | run the server's setup, which makes it the deploy user's:\ndevopsy: | $ devopsy @devopsy@one: --server-setup\n") ||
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
	old := listeningSSHD(t, host, filepath.Join(filepath.Dir(s.root), "bin"))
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
	if code != 1 || !strings.Contains(out, remote.SSHDBehindMsg+": devopsy reloads it\n") || strings.Contains(out, "devopsy: wrote ") ||
		!strings.Contains(out, "Job for ssh.service failed\n") || !strings.Contains(out, "devopsy: error: systemd did not reload ssh.service, so "+remote.SSHDBehindMsg+"\n") ||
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

// listeningSSHD gives a setup server's host an sshd that listens, run by systemd's ssh.service,
// its pid file older than anything written from now on; old sets that again (an sshd that has
// not read what was written since). A reload has sshd write its pid file again and is counted
// in the host's reloads file (sshdReloads); systemd refuses it while the host's refuse file is
// there.
func listeningSSHD(t *testing.T, host, bin string) (old func()) {
	t.Helper()
	pid := filepath.Join(host, "run", "sshd.pid")
	write(t, filepath.Join(host, "usr", "sbin", "sshd"), "#!/bin/sh\n[ \"$1\" != -T ] || echo 'pidfile /run/sshd.pid'\n", 0o755)
	old = func() {
		t.Helper()
		write(t, pid, "4242\n", 0o644)
		// The sshd of the pid file runs.
		if err := os.MkdirAll(filepath.Join(host, "proc", "4242"), 0o755); err != nil {
			t.Fatal(err)
		}
		past := time.Now().Add(-time.Hour)
		if err := os.Chtimes(pid, past, past); err != nil {
			t.Fatal(err)
		}
	}
	old()
	write(t, filepath.Join(bin, "systemctl-real"), readString(filepath.Join(bin, "systemctl")), 0o755)
	write(t, filepath.Join(bin, "systemctl"), `#!/bin/sh
case "$*" in
  "show --type=service --state=active -p Id -p MainPID *") printf 'Id=cron.service\nMainPID=10\n\nId=ssh.service\nMainPID=4242\n' ;;
  "show -p ExecStart --value ssh.service") echo '{ path=/usr/sbin/sshd ; argv[]=/usr/sbin/sshd -D }' ;;
  "show -p MainPID --value ssh.service") echo 4242 ;;
  "reload ssh.service")
    echo reload >>`+remote.Quote(filepath.Join(host, "reloads"))+`
    [ ! -e `+remote.Quote(filepath.Join(host, "refuse"))+` ] || { echo "Job for ssh.service failed" >&2; exit 1; }
    touch `+remote.Quote(pid)+` ;;
  *) exec "$(dirname "$0")/systemctl-real" "$@" ;;
esac
`, 0o755)
	return old
}

// sshdReloads is how many times listeningSSHD's systemd reloaded sshd on host.
func sshdReloads(host string) int {
	return strings.Count(readString(filepath.Join(host, "reloads")), "reload")
}

// noSystemd takes systemd from a setup server's host: no /run/systemd/system, and a systemctl
// that cannot reach one.
func noSystemd(t *testing.T, host, bin string) {
	t.Helper()
	if err := os.RemoveAll(filepath.Join(host, "run", "systemd")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(bin, "systemctl"), "#!/bin/sh\necho 'System has not been booted with systemd as init system (PID 1).' >&2\nexit 1\n", 0o755)
}

// doorFactsOf are the facts the server's devopsy prints for --project-users setup (its facts
// step, with args), read from the step's own line among what it says.
func doorFactsOf(t *testing.T, s *syncSetup, args ...string) setup.DoorFacts {
	t.Helper()
	out, code := s.run(nil, append([]string{remote.ProjectUsersFlag, "setup", "facts"}, args...)...)
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "{") {
			var f setup.DoorFacts
			if err := json.Unmarshal([]byte(l), &f); err != nil {
				t.Fatalf("the facts: %v\n%s", err, out)
			}
			return f
		}
	}
	t.Fatalf("no facts (%d):\n%s", code, out)
	return setup.DoorFacts{}
}

// doorPieceText is the text of the door's piece at path as the setup writes it on the test's
// server.
func doorPieceText(t *testing.T, path string) string {
	t.Helper()
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	self, err := filepath.EvalSymlinks(binary)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range remote.DoorPieces(me.Username, self) {
		if p.Path == path {
			return p.Text
		}
	}
	t.Fatalf("no %s among the door's pieces", path)
	return ""
}

// --project-users setup reads no piece through a Docker it refuses as not this host's (another
// host's by DOCKER_HOST, a rootless one), in its facts and in each read of its apply, as
// --server-setup's facts read nothing through one; and what it did not read it never says is
// in place, the table saying no piece is as devopsy writes it on a server that has none.
func TestProjectUsersSetupReadsNoPiecesThroughARefusedDocker(t *testing.T) {
	t.Parallel()
	s, host, space := doorSetupServer(t)
	write(t, filepath.Join(host, "docker-info.json"), `{"Name":"elsewhere","LoggingDriver":"json-file","LiveRestoreEnabled":false,"DockerRootDir":"/var/lib/docker","SecurityOptions":["name=seccomp"]}`, 0o644)
	f := doorFactsOf(t, s, space)
	// The control: no piece was read, and the host has none.
	if slices.ContainsFunc(f.Files, func(x setup.FileFact) bool { return x.Item == setup.ItemPieces }) || fileExists(filepath.Join(host, remote.DoorSudoers)) {
		t.Fatalf("the pieces were read, or are there: %+v", f.Files)
	}
	for _, e := range doorSetupEntries(f) {
		if e.Key == setup.ItemPieces && e.Level == remote.StatusInfo {
			t.Errorf("the pieces, never read and not there, said as in place: %q", e.Lines)
		}
	}
	for _, step := range []string{"facts", "apply"} {
		s.logs()
		out, _ := s.run(nil, remote.ProjectUsersFlag, "setup", step, space)
		if !strings.Contains(out, "not this host's docker.service") {
			t.Fatalf("%s: no refusal:\n%s", step, out)
		}
		// The run's first line alone: the rest is its script.
		if docker, _ := s.logs(); strings.Contains(docker, "chroot /host") {
			run := docker[strings.LastIndex(docker[:strings.Index(docker, "chroot /host")], "\n")+1:]
			t.Errorf("%s: a root run through a Docker refused as not this host's:\n%s", step, run[:strings.Index(run+"\n", "\n")])
		}
	}
}

// On a server with no systemd, set up by hand as the project-users topic says, --project-users
// setup still writes the door's pieces, none of which needs systemd: only the setup writes
// them, and add refuses a server without them.
func TestProjectUsersSetupPutsThePiecesWithoutSystemd(t *testing.T) {
	t.Parallel()
	s, host, space := doorSetupServer(t)
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	// Set up by hand: the space on a mount with nosuid and nodev, named in the config, and
	// /proc hidden for a group the deploy user is in.
	if err := os.Mkdir(space, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(host, "etc", "group"), "proc-seers:x:990:"+me.Username+"\n", 0o644)
	write(t, filepath.Join(host, procMounts), "proc /proc proc rw,nosuid,nodev,noexec,relatime,gid=990,hidepid=invisible 0 0\n"+space+" "+space+" ext4 rw,nosuid,nodev,relatime 0 0\n", 0o644)
	setupConfig(t, s, "door:\n  space: "+space+"\n")
	if err := os.RemoveAll(filepath.Join(host, "run", "systemd")); err != nil {
		t.Fatal(err)
	}
	out, _ := s.run(nil, "@devopsy@one:", "--project-users", "setup", "--yes")
	// The control: the space and /proc read as set, and systemd as missing.
	if !strings.Contains(out, "is on a mount with nosuid and nodev") || !strings.Contains(out, "set up outside devopsy and left as it is") || !strings.Contains(out, "systemd is not this host's init") {
		t.Fatalf("a server set up by hand, with no systemd:\n%s", out)
	}
	var missing []string
	for _, p := range []string{remote.DoorSudoers, remote.DoorKeysCommand, remote.DoorSSHDropIn} {
		if !fileExists(filepath.Join(host, p)) {
			missing = append(missing, p)
		}
	}
	if len(missing) > 0 {
		t.Errorf("on a server with no systemd, where only the setup writes them, no %s:\n%s", strings.Join(missing, ", "), out)
	}
}

// On a host with no systemd the setup never says it reloads sshd, neither in its note before it
// asks nor in its plan's line for an sshd behind its config: it writes the pieces, and the
// reload is the admin's. With systemd, those are its words, and it reloads as they say.
func TestProjectUsersSetupPromisesNoReloadItCannotDo(t *testing.T) {
	t.Parallel()
	const note = "devopsy reloads sshd through systemd once its drop-in is in place"
	planned := remote.SSHDBehindMsg + ": devopsy reloads it"
	// The control, with systemd: these are the words, and devopsy does what they say.
	s, host, space := doorSetupServer(t)
	old := listeningSSHD(t, host, filepath.Join(filepath.Dir(s.root), "bin"))
	if out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes"); code != 0 || !strings.Contains(out, note) || sshdReloads(host) != 1 {
		t.Fatalf("the control, a first setup with systemd (%d, %d reloads):\n%s", code, sshdReloads(host), out)
	}
	old()
	if out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", "--yes"); code != 0 || !strings.Contains(out, planned) || sshdReloads(host) != 2 {
		t.Fatalf("the control, an sshd behind with systemd (%d, %d reloads):\n%s", code, sshdReloads(host), out)
	}
	s, host, space = doorSetupServer(t)
	bin := filepath.Join(filepath.Dir(s.root), "bin")
	listeningSSHD(t, host, bin)
	noSystemd(t, host, bin)
	out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes")
	// The control: the setup said there is no systemd, and put the pieces all the same.
	if !strings.Contains(out, "systemd is not this host's init") || !fileExists(filepath.Join(host, remote.DoorSSHDropIn)) {
		t.Fatalf("a first setup with no systemd (%d):\n%s", code, out)
	}
	if strings.Contains(out, note) {
		t.Errorf("with no systemd, the setup says it reloads sshd through systemd, then cannot (%d):\n%s", code, out)
	}
	// Again, sshd still behind the drop-in the first run wrote.
	if out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes"); strings.Contains(out, planned) || strings.Contains(out, note) {
		t.Errorf("with no systemd and sshd behind, the setup plans a reload it cannot do (%d):\n%s", code, out)
	}
}

// The setup says it reloads sshd for a drop-in sshd refuses only where the run reloads, with
// systemd, and there says it before it asks: the reload has sshd read every other change to its
// config it had not read yet, so the admin is told before agreeing. The plan's line says sshd
// takes its config with devopsy's drop-in, checked on a copy before anything is written; with no
// systemd, the run writes the drop-in again and says the reload is the admin's. With no terminal
// the setup stops at its question, so what it printed then is what it says before it asks.
func TestProjectUsersSetupSaysTheReloadOfARefusedDropInWhereItReloads(t *testing.T) {
	t.Parallel()
	// The plan's line with systemd ends here; with none it goes on to leave the reload to the admin.
	const promise = "it takes it with devopsy's drop-in, which devopsy writes\n"
	text := doorPieceText(t, remote.DoorSSHDropIn)
	// first is a first setup of a server whose sshd listens and refuses its config while
	// devopsy's drop-in holds a line of the admin's: what it said stopped at its question, then
	// what it said with --yes.
	first := func(systemd bool) (asked, out string, code int, host, dropIn string) {
		t.Helper()
		s, host, space := doorSetupServer(t)
		bin := filepath.Join(filepath.Dir(s.root), "bin")
		listeningSSHD(t, host, bin)
		if !systemd {
			noSystemd(t, host, bin)
		}
		dropIn = filepath.Join(host, remote.DoorSSHDropIn)
		write(t, dropIn, text+"Foo yes\n", 0o644)
		write(t, filepath.Join(host, "usr", "sbin", "sshd"), `#!/bin/sh
if grep -q '^Foo' "$`+remote.HostRootEnv+remote.DoorSSHDropIn+`" 2>/dev/null; then
  echo "`+remote.DoorSSHDropIn+`: line 14: Bad configuration option: Foo" >&2
  exit 255
fi
[ "$1" != -T ] || echo 'pidfile /run/sshd.pid'
`, 0o755)
		asked, code = s.run(nil, "@devopsy@one:", "--project-users", "setup", space)
		// The control: the setup showed its plan and stopped at its question, nothing changed.
		if code != 1 || !strings.Contains(asked, "asks first, and there is no terminal to ask at") || !strings.Contains(asked, remote.SSHDRefusesMsg(remote.DoorSSHDropIn)) || readString(dropIn) == text {
			t.Fatalf("the control, a setup stopped at its question, systemd %v (%d):\n%s", systemd, code, asked)
		}
		out, code = s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes")
		return asked, out, code, host, dropIn
	}
	// The control, with systemd: these are the words, and devopsy does what they say.
	asked, out, code, host, dropIn := first(true)
	if code != 0 || !strings.Contains(out, promise) || readString(dropIn) != text || sshdReloads(host) != 1 {
		t.Fatalf("the control, a refused drop-in with systemd (%d, %d reloads):\n%s", code, sshdReloads(host), out)
	}
	if !strings.Contains(asked, "reload") {
		t.Errorf("the setup reloads sshd once sshd takes its drop-in, and said nothing of a reload before it asked:\n%s", asked)
	}
	_, out, code, host, dropIn = first(false)
	// The control: the drop-in is written again, and the run says who reloads sshd.
	if readString(dropIn) != text || sshdReloads(host) != 0 || !strings.Contains(out, "devopsy reloads it only through systemd, which is not this host's init") {
		t.Fatalf("a refused drop-in with no systemd (%d, %d reloads):\n%s", code, sshdReloads(host), out)
	}
	if strings.Contains(out, promise) {
		t.Errorf("with no systemd, the setup says it reloads sshd once sshd takes its drop-in, then does not (%d):\n%s", code, out)
	}
}

// The setup's note before it asks promises a reload of sshd only where the run reloads: a
// drop-in whose mode alone changed (a hardening script's 600 on sshd_config.d) gets its mode
// back with no new text and no new modification time, and sshd is not reloaded for it.
func TestProjectUsersSetupPromisesNoReloadForAModeAlone(t *testing.T) {
	t.Parallel()
	const note = "devopsy reloads sshd through systemd once its drop-in is in place"
	s, host, space := doorSetupServer(t)
	listeningSSHD(t, host, filepath.Join(filepath.Dir(s.root), "bin"))
	// The control: a first setup writes the drop-in and reloads sshd, as its note says.
	if out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes"); code != 0 || !strings.Contains(out, note) || sshdReloads(host) != 1 {
		t.Fatalf("the control, a first setup (%d, %d reloads):\n%s", code, sshdReloads(host), out)
	}
	// The drop-in's mode alone changed.
	if err := os.Chmod(filepath.Join(host, remote.DoorSSHDropIn), 0o600); err != nil {
		t.Fatal(err)
	}
	out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", "--yes")
	if strings.Contains(out, note) && sshdReloads(host) == 1 {
		t.Errorf("the setup promises a reload of sshd for a drop-in whose mode alone changed, and reloads nothing (%d):\n%s", code, out)
	}
}

// The apply's check of the pieces after their run fails the setup when it cannot be made (Docker
// gone between the run and the check: a daemon restarting, out of memory), said, as the first
// read that does not run stops every step: a check not made is no piece in place, and the
// server is not called ready.
func TestProjectUsersSetupSaysAPiecesCheckItCouldNotMake(t *testing.T) {
	t.Parallel()
	s, host, space := doorSetupServer(t)
	bin := filepath.Join(filepath.Dir(s.root), "bin")
	// Docker stops answering the pieces' read once their drop-in is there: the reads after
	// the pieces' run, never those before it.
	write(t, filepath.Join(bin, "docker-real"), readString(filepath.Join(bin, "docker")), 0o755)
	replaceFake(t, filepath.Join(bin, "docker"), `#!/bin/sh
h=${DEVOPSY_INTERNAL_HOST_ROOT:-/nonexistent}
case "$*" in
  "run --rm --network "*"/:/host:ro"*"echo `+remote.DoorSSHDNone+`"*)
    [ ! -e "$h`+remote.DoorSSHDropIn+`" ] || { : >"$h/read-failed"; echo "Cannot connect to the Docker daemon" >&2; exit 125; } ;;
esac
exec "$(dirname "$0")/docker-real" "$@"
`)
	out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes")
	// The control: the pieces' run went, and the read after it did not.
	if !fileExists(filepath.Join(host, remote.DoorSSHDropIn)) || !fileExists(filepath.Join(host, "read-failed")) {
		t.Fatalf("the pieces were not put, or their read after it ran (%d):\n%s", code, out)
	}
	if code == 0 {
		t.Errorf("the pieces' check after their run could not be made, and the setup ends as done, saying nothing of it (%d):\n%s", code, out)
	}
}

// The door's pieces' read, their run and the check after it, and --server-info's read, see the
// sshd that listens on a host that hides processes (/proc mounted hidepid=invisible with a
// group's gid, as the setup's own hiding mounts it, the step before the pieces' run) and runs
// Docker under AppArmor. The fake docker shows a root run /proc as such a host does: sshd's
// entry hidden from a root with Docker's default capabilities, still hidden with SYS_PTRACE
// alone (the docker-default profile refuses the ptrace read of a peer outside it), and there
// only with both SYS_PTRACE and apparmor=unconfined. A read that loses either takes sshd for
// gone, so the run would write the drop-in, reload nothing and say nothing.
func TestProjectUsersSetupSeesSSHDUnderAppArmorOnAHostHidingProcesses(t *testing.T) {
	t.Parallel()
	s, host, space := doorSetupServer(t)
	bin := filepath.Join(filepath.Dir(s.root), "bin")
	old := listeningSSHD(t, host, bin)
	write(t, filepath.Join(bin, "docker-real"), readString(filepath.Join(bin, "docker")), 0o755)
	replaceFake(t, filepath.Join(bin, "docker"), `#!/bin/sh
h=$`+remote.HostRootEnv+`
case " $* " in
  *" chroot /host "*)
    sees=1
    if grep -q '^proc /proc .*gid=.*hidepid=invisible' "$h/proc/mounts" 2>/dev/null; then
      case " $* " in *" --cap-add SYS_PTRACE "*) ;; *) sees= ;; esac
      case " $* " in *" --security-opt apparmor=unconfined "*) ;; *) sees= ;; esac
    fi
    if [ -n "$sees" ]; then mkdir -p "$h/proc/4242"; else rm -rf "$h/proc/4242"; fi ;;
esac
exec "$(dirname "$0")/docker-real" "$@"
`)
	const reloaded = "devopsy: reloaded sshd (ssh.service), which now reads " + remote.DoorSSHDropIn + "\n"
	// A first setup hides /proc, then writes the drop-in: its run sees sshd and reloads it.
	out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes")
	if code != 0 || !strings.Contains(out, "devopsy: hid each user's processes from the others") || !strings.Contains(out, "devopsy: wrote "+remote.DoorSSHDropIn+"\n") ||
		!strings.Contains(out, reloaded) || sshdReloads(host) != 1 {
		t.Fatalf("a first setup on a host under AppArmor (%d, %d reloads):\n%s", code, sshdReloads(host), out)
	}
	// An sshd behind its drop-in, /proc hidden: --server-info's read sees it, and so do the
	// setup's facts and its run.
	old()
	if info, _ := s.run(nil, "@devopsy@one:", "--server-info"); !strings.Contains(info, remote.SSHDBehindMsg) {
		t.Errorf("--server-info with sshd behind its drop-in on a host hiding processes under AppArmor:\n%s", info)
	}
	out, code = s.run(nil, "@devopsy@one:", "--project-users", "setup", "--yes")
	if code != 0 || !strings.Contains(out, remote.SSHDBehindMsg+": devopsy reloads it\n") || !strings.Contains(out, reloaded) || sshdReloads(host) != 2 {
		t.Errorf("a setup with sshd behind its drop-in on a host hiding processes under AppArmor (%d, %d reloads):\n%s", code, sshdReloads(host), out)
	}
}

// The setup puts the pieces on a host where sshd has not made its privilege separation
// directory yet (/run/sshd, which a socket's sshd not started yet has not made): sshd -T
// failing for it is no config sshd refuses, and sshd's start makes the directory first.
func TestProjectUsersSetupPutsThePiecesBeforeSSHDMadeItsDirectory(t *testing.T) {
	t.Parallel()
	s, host, space := doorSetupServer(t)
	// sshd as OpenSSH checks its config as root: refused with no /run/sshd.
	write(t, filepath.Join(host, "usr", "sbin", "sshd"), `#!/bin/sh
[ -d "$`+remote.HostRootEnv+`/run/sshd" ] || { echo "Missing privilege separation directory: /run/sshd" >&2; exit 255; }
[ "$1" != -T ] || echo 'pidfile /run/sshd.pid'
`, 0o755)
	out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes")
	if code != 0 || strings.Contains(out, "sshd refuses its config") || !fileExists(filepath.Join(host, remote.DoorSSHDropIn)) {
		t.Errorf("a setup before sshd made its directory (%d):\n%s", code, out)
	}
}

// devopsy's own drop-in edited by hand into a line sshd refuses is written again, as any piece
// edited by hand is, whatever notices sshd prints before its refusal (an option OpenSSH dropped,
// still in sshd_config, noted on every run): sshd takes devopsy's text, and the run checks it
// with sshd -t before it stays.
func TestProjectUsersSetupWritesAgainADropInSSHDRefuses(t *testing.T) {
	t.Parallel()
	text := doorPieceText(t, remote.DoorSSHDropIn)
	// The line the admin added is the drop-in's last.
	refusal := remote.DoorSSHDropIn + ` line 14: unsupported option "maybe".`
	for name, notice := range map[string]string{
		"no notice":      "",
		"a notice first": `echo "/etc/ssh/sshd_config line 5: Deprecated option UsePrivilegeSeparation" >&2` + "\n",
	} {
		s, host, space := doorSetupServer(t)
		dropIn := filepath.Join(host, remote.DoorSSHDropIn)
		write(t, dropIn, text+"\tPermitUserRC maybe\n", 0o644)
		// sshd says its notice on every run, and refuses the drop-in while it holds the line.
		write(t, filepath.Join(host, "usr", "sbin", "sshd"), `#!/bin/sh
`+notice+`if grep -q 'PermitUserRC maybe' "$`+remote.HostRootEnv+remote.DoorSSHDropIn+`" 2>/dev/null; then
  echo '`+refusal+`' >&2
  exit 255
fi
`, 0o755)
		out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes")
		if code != 0 || readString(dropIn) != text {
			t.Errorf("%s: a setup over its own drop-in edited into one sshd refuses (%d):\n%s", name, code, out)
		}
	}
}

// The setup judges a piece that is a link as it puts it: a link whose file has devopsy's text
// is kept as it is, that file's mode included (a file devopsy may not own), so a second setup
// has nothing to write for it, and add has no piece to refuse for.
func TestProjectUsersSetupJudgesALinkedPieceAsItPutsIt(t *testing.T) {
	t.Parallel()
	s, host, space := doorSetupServer(t)
	// The keys command a link to a file of devopsy's text in another mode.
	target := filepath.Join(host, "opt", "devopsy-keys")
	write(t, target, doorPieceText(t, remote.DoorKeysCommand), 0o700)
	if err := os.MkdirAll(filepath.Join(host, filepath.Dir(remote.DoorKeysCommand)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(host, remote.DoorKeysCommand)); err != nil {
		t.Fatal(err)
	}
	out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes")
	if code != 0 {
		t.Errorf("a setup over a linked keys command in another mode (%d):\n%s", code, out)
	}
	out, code = s.run(nil, "@devopsy@one:", "--project-users", "setup", "--yes")
	if code != 0 || strings.Contains(out, remote.DoorKeysCommand) {
		t.Errorf("a second setup over that link (%d):\n%s", code, out)
	}
}

// A config sshd refuses for a file other than devopsy's drop-in stops every step of
// --project-users setup before anything changes, said with what sshd said, and the server is
// never called ready: on a first setup, with a piece to write, with every piece in sync, and
// with devopsy's drop-in edited and another step to apply. sshd names the file it refuses, so
// an edited drop-in is no reason to go on; a setup applied in part is a state nobody chose,
// and add refuses such a server all the same. sshd checks devopsy's drop-in on a copy of its
// config as the facts are read, so the setup asks nothing, reading the host as root read-only
// and never writing it.
func TestProjectUsersSetupChangesNothingWhileSSHDRefusesAnotherFile(t *testing.T) {
	t.Parallel()
	refusing := func(host, file string) {
		write(t, filepath.Join(host, "usr", "sbin", "sshd"), "#!/bin/sh\necho \""+file+": line 1: Bad configuration option: Bogus\" >&2\nexit 255\n", 0o755)
	}
	const bogus = "/etc/ssh/sshd_config.d/zz-bogus.conf"
	// A first setup, sshd refusing a file of the admin's before devopsy wrote anything there.
	s, host, space := doorSetupServer(t)
	refusing(host, bogus)
	out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space)
	// The control: the setup fails with what sshd said, the server as it was.
	if code != 1 || !strings.Contains(out, remote.SSHDRefusesMsg(bogus+": line 1: Bad configuration option: Bogus")) || fileExists(space) {
		t.Fatalf("the control, a first setup with sshd refusing its config (%d):\n%s", code, out)
	}
	if strings.Contains(out, "asks first") {
		t.Errorf("the setup asks to apply a plan that sshd's config stops whole (%d):\n%s", code, out)
	}
	s.logs()
	out, code = s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes")
	docker, _ := s.logs()
	// The control: the setup fails, the pieces read as root, the host's root read-only.
	if code != 1 || !strings.Contains(out, remote.SSHDRefusesMsg("")) || !strings.Contains(docker, " -v /:/host:ro --pull never ") {
		t.Fatalf("a first setup on a server whose sshd refuses its config (%d):\n%s\n%s", code, out, docker)
	}
	if strings.Contains(docker, " -v /:/host --pull never ") {
		t.Errorf("a first setup that sshd's config stops wrote the host as root, with no drop-in of devopsy's there (%d):\n%s", code, out)
	}
	var made []string
	for what, path := range map[string]string{
		"the project users' directory": space,
		"the sudo rules":               filepath.Join(host, remote.DoorSudoers),
		"the door's docker":            filepath.Join(host, remote.DoorDockerLink),
	} {
		if _, err := os.Lstat(path); err == nil {
			made = append(made, what)
		}
	}
	if strings.Contains(out, "hid each user's processes from the others") {
		made = append(made, "/proc hidden")
	}
	if len(made) > 0 {
		slices.Sort(made)
		t.Errorf("a first setup that sshd's config stops changed the server before it failed (%s):\n%s", strings.Join(made, ", "), out)
	}
	// A server set up, then sshd refusing a file of the admin's, with another piece to write
	// (the sudo rules gone).
	s, host, space = doorSetupServer(t)
	if out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes"); code != 0 {
		t.Fatalf("a first setup (%d):\n%s", code, out)
	}
	refusing(host, bogus)
	if err := os.Remove(filepath.Join(host, remote.DoorSudoers)); err != nil {
		t.Fatal(err)
	}
	out, code = s.run(nil, "@devopsy@one:", "--project-users", "setup", "--yes")
	if code == 0 || fileExists(filepath.Join(host, remote.DoorSudoers)) || !strings.Contains(out, remote.SSHDRefusesMsg("")) {
		t.Errorf("a setup with a piece to write and sshd refusing its config (%d):\n%s", code, out)
	}
	write(t, filepath.Join(host, "usr", "sbin", "sshd"), "#!/bin/sh\nexit 0\n", 0o755)
	if out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", "--yes"); code != 0 || !fileExists(filepath.Join(host, remote.DoorSudoers)) {
		t.Fatalf("the sudo rules written again, sshd taking its config (%d):\n%s", code, out)
	}
	// The same server, its pieces now all in sync, sshd refusing as before.
	refusing(host, bogus)
	out, code = s.run(nil, "@devopsy@one:", "--project-users", "setup", "--yes")
	if code == 0 || strings.Contains(out, "ready for project users") || !strings.Contains(out, remote.SSHDRefusesMsg("")) {
		t.Errorf("a setup whose sshd refuses its config, the drop-in in sync, calls the server ready (%d):\n%s", code, out)
	}
	// The admin's line in devopsy's drop-in, a file of the admin's sshd refuses whatever the
	// drop-in says, and another step with a change to make: /proc's unit edited.
	drop := filepath.Join(host, remote.DoorSSHDropIn)
	write(t, drop, readString(drop)+"# allowed by the admin\n", 0o644)
	refusing(host, "/etc/ssh/sshd_config.d/zz-site.conf")
	unit := filepath.Join(host, setup.ProcUnit)
	edited := readString(unit) + "# edited\n"
	write(t, unit, edited, 0o644)
	out, code = s.run(nil, "@devopsy@one:", "--project-users", "setup", "--yes")
	// The control: the setup fails, sshd refusing its config either way.
	if code == 0 || !strings.Contains(out, remote.SSHDRefusesMsg("/etc/ssh/sshd_config.d/zz-site.conf: line 1")) {
		t.Fatalf("the control, a setup with sshd refusing another file (%d):\n%s", code, out)
	}
	if readString(unit) != edited {
		t.Errorf("the setup changed the server though sshd refuses another file than devopsy's drop-in, then failed on it (%d):\n%s", code, out)
	}
}

// While sshd refuses its config and devopsy's drop-in is not in place (a first setup, or one
// edited), with the pieces refused for something else (a real docker where the door's goes),
// the apply makes what the facts say goes and nothing else: sshd's check of devopsy's drop-in is
// in the facts, so the plan shown and the question asked are what runs.
func TestProjectUsersSetupAppliesWhatItsFactsSayGoesWhileSSHDRefuses(t *testing.T) {
	t.Parallel()
	s, host, space := doorSetupServer(t)
	// A real docker where the door's goes: the pieces refused, the other steps going, as
	// TestProjectUsersSetupRefusesARealDocker has them.
	write(t, filepath.Join(host, remote.DoorDockerLink), "#!/bin/sh\n", 0o755)
	// sshd refusing a file of the admin's, devopsy's drop-in not there yet.
	write(t, filepath.Join(host, "usr", "sbin", "sshd"), "#!/bin/sh\necho \"/etc/ssh/sshd_config.d/zz.conf: line 1: Bad configuration option: Bogus\" >&2\nexit 255\n", 0o755)
	f := doorFactsOf(t, s, space)
	// The control: sshd's refusal read, the pieces refused, the drop-in not in place.
	if f.SSHDRefuses == "" || f.Goes(setup.StepPieces) || !dropInChanges(f) {
		t.Fatalf("the control, the facts (refuses %q, pieces go %v, drop-in changes %v): %+v", f.SSHDRefuses, f.Goes(setup.StepPieces), dropInChanges(f), f.Refusals)
	}
	out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes")
	if made := fileExists(space); made != f.Goes(setup.StepSpace) {
		t.Errorf("the facts say the project users' directory goes: %v; the apply made it: %v (%d):\n%s", f.Goes(setup.StepSpace), made, code, out)
	}
	if hid := strings.Contains(out, "hid each user's processes from the others"); hid != f.Goes(setup.StepProcesses) {
		t.Errorf("the facts say process hiding goes: %v; the apply hid them: %v (%d):\n%s", f.Goes(setup.StepProcesses), hid, code, out)
	}
}

// A config sshd refuses stops every step, said with what sshd said, unless sshd takes it with
// devopsy's drop-in and the pieces' step, which writes it, goes: a check of the drop-in that
// could not run (a directory where it goes, no mount namespace allowed) never said sshd takes
// it, and pieces refused for something else (a real docker where the door's goes) write no
// drop-in, so a setup applied in part would leave a server add refuses.
func TestProjectUsersSetupStopsEveryStepWhileSSHDRefusesItsConfig(t *testing.T) {
	t.Parallel()
	const refusal = `echo "/etc/ssh/sshd_config.d/zz.conf: line 1: Bad configuration option: Bogus" >&2; exit 255`
	for name, c := range map[string]struct {
		sshd string
		more func(s *syncSetup, host string)
	}{
		"a directory where the drop-in goes": {refusal, func(_ *syncSetup, host string) {
			if err := os.MkdirAll(filepath.Join(host, remote.DoorSSHDropIn), 0o755); err != nil {
				t.Fatal(err)
			}
		}},
		"no mount namespace allowed": {refusal, func(s *syncSetup, _ string) {
			replaceFake(t, filepath.Join(filepath.Dir(s.root), "bin", "unshare"), "#!/bin/sh\necho 'unshare: unshare failed: Operation not permitted' >&2\nexit 1\n")
		}},
		// sshd takes its config with devopsy's drop-in, which these pieces would not write.
		"a real docker where the door's goes": {`grep -qs AuthorizedKeysCommandUser "$` + remote.HostRootEnv + remote.DoorSSHDropIn + `" || { ` + refusal + `; }`, func(_ *syncSetup, host string) {
			write(t, filepath.Join(host, remote.DoorDockerLink), "#!/bin/sh\n", 0o755)
		}},
	} {
		s, host, space := doorSetupServer(t)
		c.more(s, host)
		write(t, filepath.Join(host, "usr", "sbin", "sshd"), "#!/bin/sh\n"+c.sshd+"\n", 0o755)
		f := doorFactsOf(t, s, space)
		// The control: sshd's refusal read, the pieces refused.
		if f.SSHDRefuses == "" || f.Goes(setup.StepPieces) {
			t.Fatalf("%s: the control, the facts (refuses %q, takes %v): %+v", name, f.SSHDRefuses, f.DropInTakes, f.Refusals)
		}
		if !f.NoneGoes() {
			t.Errorf("%s: the facts let steps go over a config sshd refuses: %+v", name, f.Refusals)
		}
		out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes")
		if !strings.Contains(out, remote.SSHDRefusesMsg("/etc/ssh/sshd_config.d/zz.conf")) {
			t.Errorf("%s: the setup does not say sshd refuses its config (%d):\n%s", name, code, out)
		}
		if fileExists(space) || strings.Contains(out, "hid each user's processes from the others") {
			t.Errorf("%s: the setup changed the server over a config sshd refuses (%d):\n%s", name, code, out)
		}
	}
}

// Something other than a file or a link where sshd's drop-in goes (a directory, a link to one)
// refuses the pieces in the facts, before anything is written, sshd's check unable to write the
// drop-in in its copy: the plan says so, and the apply writes no sudo rules before failing on the
// drop-in, as the facts refuse a real docker where the door's goes.
func TestProjectUsersSetupPlansNoDropInItCannotWrite(t *testing.T) {
	t.Parallel()
	s, host, space := doorSetupServer(t)
	dropIn := filepath.Join(host, remote.DoorSSHDropIn)
	if err := os.MkdirAll(dropIn, 0o755); err != nil {
		t.Fatal(err)
	}
	f := doorFactsOf(t, s, space)
	if f.Goes(setup.StepPieces) {
		t.Errorf("the facts let the pieces go over a directory where sshd's drop-in goes: %+v", f.Refusals)
	}
	out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes")
	if code == 0 || fileExists(filepath.Join(host, remote.DoorSudoers)) || !strings.Contains(out, remote.DropInUncheckedMsg(remote.DoorSSHDropIn+" is a directory")) {
		t.Errorf("a setup over a directory where sshd's drop-in goes (%d):\n%s", code, out)
	}
}

// The apply's check after the pieces' run holds a reload the run made and confirmed, under a
// file of sshd's config dated ahead of the clock (a boot on a clock ahead, cloud-init's file
// written then, sshd started after it): the run reloads a drop-in it wrote whatever the times
// say, so the check, which still reads sshd as behind by the times, must not fail on it.
func TestProjectUsersSetupHoldsAReloadUnderAConfigFileDatedAhead(t *testing.T) {
	t.Parallel()
	s, host, space := doorSetupServer(t)
	bin := filepath.Join(filepath.Dir(s.root), "bin")
	listeningSSHD(t, host, bin)
	// systemd's reload has sshd write its pid file by the clock, as sshd does (listeningSSHD's),
	// older than the one it wrote on the clock ahead.
	now := time.Now()
	// A boot on a clock an hour ahead, stepped back since: a file of sshd's config written then,
	// sshd started after it.
	ahead := now.Add(time.Hour)
	conf := filepath.Join(host, "etc", "ssh", "sshd_config.d", "50-cloud-init.conf")
	write(t, conf, "PasswordAuthentication no\n", 0o644)
	for file, at := range map[string]time.Time{conf: ahead.Add(-time.Minute), filepath.Join(host, "run", "sshd.pid"): ahead} {
		if err := os.Chtimes(file, at, at); err != nil {
			t.Fatal(err)
		}
	}
	out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes")
	// The control: the drop-in written, sshd reloaded once and the reload confirmed.
	if sshdReloads(host) != 1 || !strings.Contains(out, "devopsy: reloaded sshd (ssh.service)") || !fileExists(filepath.Join(host, remote.DoorSSHDropIn)) {
		t.Fatalf("the control, a first setup reloading sshd (%d, %d reloads):\n%s", code, sshdReloads(host), out)
	}
	if code != 0 || strings.Contains(out, "what was applied did not hold") {
		t.Errorf("the setup reloaded sshd and confirmed it, then fails on a file of sshd's config dated ahead of the clock (%d):\n%s", code, out)
	}
	// Again: the file still ahead reads as sshd behind, so the setup reloads sshd again, and
	// holds what it confirmed.
	out, code = s.run(nil, "@devopsy@one:", "--project-users", "setup", "--yes")
	if code != 0 || strings.Contains(out, "what was applied did not hold") {
		t.Errorf("a second setup under a file of sshd's config dated ahead (%d, %d reloads):\n%s", code, sshdReloads(host), out)
	}
}
