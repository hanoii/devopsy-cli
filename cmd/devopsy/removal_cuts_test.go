package main

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/images"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/setup"
	"github.com/hanoii/devopsy-cli/internal/testfile"
	"github.com/hanoii/devopsy-cli/internal/uids"
)

// removalCut is a server as a removal cut after some of its writes leaves it, and the ways to
// settle it: every write of a removal is atomic, so a session cut anywhere leaves one of the
// states these build, cumulatively, in the order a removal writes them.
type removalCut struct {
	t                                                                   *testing.T
	home, space, bin, ended, host                                       string
	entry, keys, syncKeys, logins, record, ending, removing, destroying string
	id                                                                  string
}

const (
	cutKept    = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIPkVz0SeYpQpDNG2uM1BtNSy2LkZ2w3gYBGsgWAIEtxd laptop\n"
	cutRemoved = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIEuaxIKUCdcH/5b0njntAmDSby4e2SdCbfB+x/kDNl8g ci\n"
)

// newRemovalCut is a project user, shop's, as add and its use leave it: its entry, two keys, a
// sync key, its logins and its record of claimed images. Its keys scripts run with a devopsy
// that is this test binary's end flag (TestMain, DEVOPSY_TEST_ENDED), a fake flock and id.
//
// Not parallel: it sets DEVOPSY_HOME (t.Setenv), where the door's config, keys and marks are,
// and the host's root, where its activity log is: a server set up.
func newRemovalCut(t *testing.T) *removalCut {
	t.Helper()
	home := t.TempDir()
	t.Setenv("DEVOPSY_HOME", home)
	c := newRemovalCutIn(t, home)
	t.Setenv(remote.HostRootEnv, c.host)
	return c
}

// newRemovalCutIn is newRemovalCut with its config in home (DEVOPSY_HOME), unset: for a test
// that runs devopsy's binary on it (env). Its user has its project id, in the live users' list;
// its server is set up, its activity log in host.
func newRemovalCutIn(t *testing.T, home string) *removalCut {
	t.Helper()
	c := &removalCut{t: t, home: home, space: t.TempDir(), bin: t.TempDir(), host: t.TempDir()}
	write(t, filepath.Join(home, setup.RecordFile), "devopsy: 0.1.0\n", 0o600)
	write(t, filepath.Join(c.host, activity.Path), "", 0o640)
	c.ended = filepath.Join(c.bin, "ended")
	who := door.UserOf("shop")
	doorDir := filepath.Join(home, "door")
	c.entry = filepath.Join(doorDir, "users", who+".yaml")
	c.keys, c.syncKeys = filepath.Join(doorDir, "keys", who), filepath.Join(doorDir, "sync-keys", who)
	c.logins = filepath.Join(door.LoginsDirOf(c.space, "shop"), "config.json")
	c.record = door.ImagesFileOf(c.space, "shop")
	c.ending, c.removing, c.destroying = c.keys+".ending", c.keys+".removing", c.keys+".destroying"
	write(t, filepath.Join(home, remote.ConfigFile), "door:\n  space: "+c.space+"\n", 0o600)
	write(t, c.entry, "project: shop\n", 0o600)
	c.id = door.ProjectIDFileOf(doorDir, "shop")
	write(t, c.id, "00000000000000aa\n", 0o600)
	// Its reads' lock, which the flush of its turns leaves.
	write(t, doorReadLockOf(turnsUnder(doorDir, "00000000000000aa")), "", 0o600)
	write(t, door.LiveUsersOf(doorDir), who+" shop 00000000000000aa\n", 0o600)
	write(t, door.GenerationCounterOf(doorDir, "shop"), "2\n", 0o600)
	write(t, door.GenerationLockOf(doorDir, "shop", 2), "", 0o600)
	write(t, c.keys, cutRemoved+cutKept, 0o600)
	write(t, c.syncKeys, `restrict,command="true" ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIEuaxIKUCdcH/5b0njntAmDSby4e2SdCbfB+x/kDNl8g devopsy-sync-1`+"\n", 0o600)
	write(t, c.logins, "{}\n", 0o600)
	write(t, c.record, "sha256:1\n", 0o600)
	write(t, c.record+".lock", "", 0o600)
	for name, body := range map[string]string{
		"flock":   "exit 0",
		"id":      `case "$1" in -nG) echo devopsy ;; -u) [ "$2" = ` + who + ` ] && echo 59999 || /usr/bin/id -u ;; *) exit 1 ;; esac`,
		"devopsy": `exec env DEVOPSY_TEST_ENDED=` + c.ended + ` ` + os.Args[0] + ` "$@"`,
	} {
		if err := testfile.Write(filepath.Join(c.bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return c
}

// userRemovalSteps are a user's removal's writes, in order (removeProjectUser, finishRemoval),
// each applied to a removalCut by hand as the removal makes it.
var userRemovalSteps = []string{"its mark", "its end's mark", "the keys", "the end", "what was kept", "the end's mark gone"}

// cutAfter applies the first n of userRemovalSteps.
func (c *removalCut) cutAfter(n int) {
	c.t.Helper()
	for _, step := range userRemovalSteps[:n] {
		var err error
		switch step {
		case "its mark":
			err = os.WriteFile(c.removing, []byte("shop\n"), 0o600)
		case "its end's mark":
			err = os.WriteFile(c.ending, nil, 0o600)
		case "the keys":
			err = os.WriteFile(c.keys, nil, 0o600)
		case "the end":
			if err = os.Remove(c.syncKeys); err == nil {
				err = c.fakeEnd("devopsy-shop")
			}
		case "what was kept":
			err = removeKept(c.space, "shop")
		case "the end's mark gone":
			err = os.Remove(c.ending)
		}
		if err != nil {
			c.t.Fatalf("%s: %v", step, err)
		}
	}
}

// script runs a keys script, as --ssh-keys runs it for the deploy user, behind a head.
func (c *removalCut) script(body, stdin string) string {
	c.t.Helper()
	cmd := exec.Command("sh", "-c", remote.ProofTaken()+body)
	cmd.Env = []string{"HOME=" + c.home, "DEVOPSY_HOME=" + c.home, "PATH=" + c.bin + ":/usr/bin:/bin"}
	cmd.Stdin = strings.NewReader(stdin)
	out, _ := cmd.CombinedOutput()
	return string(out)
}

// fakeEnd is the user's end as the removal's own end func, recorded as the flag's is.
func (c *removalCut) fakeEnd(who string) error {
	f, err := os.OpenFile(c.ended, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteString(who + "\n")
	return err
}

// removedLeft is what a removed user still has that it must not, and its entry, its id and its
// line in the live users' list if it lost them, which a removal keeps: nil once its removal is
// done.
func (c *removalCut) removedLeft() []string {
	var left []string
	if !fileExists(c.entry) {
		left = append(left, "no entry, which holds its names")
	}
	if !fileExists(c.id) || !strings.Contains(readString(door.LiveUsersOf(filepath.Dir(filepath.Dir(c.id)))), "devopsy-shop shop 00000000000000aa\n") {
		left = append(left, "no id in the live users' list, while its containers may still be there")
	}
	if readString(door.GenerationCounterOf(filepath.Dir(filepath.Dir(c.id)), "shop")) != "2\n" {
		left = append(left, "no record of its starts, while its containers may still be there")
	}
	for name, f := range map[string]string{"its sync keys": c.syncKeys, "its logins": c.logins, "its record": c.record,
		"its record's lock": c.record + ".lock", "its end's mark": c.ending, "its removal's mark": c.removing} {
		if fileExists(f) {
			left = append(left, name)
		}
	}
	// What sshd takes, by the keys command itself.
	var taken bytes.Buffer
	if authorizedKeysOf(&taken, "devopsy-shop") != 0 || strings.Contains(taken.String(), "ssh-") || remote.KeysLeft(c.keys) {
		left = append(left, "keys sshd takes")
	}
	if !strings.Contains(readString(c.ended), "devopsy-shop") {
		left = append(left, "its processes, never ended")
	}
	return left
}

// A user's removal cut after any of its writes (a session gone, a failure) is finished by every
// way of settling it, whichever comes first: a removal asked again, a listing of the user's
// keys, a key's removal of a key the user had: once it is, the removed user has nothing left
// but its entry (no keys sshd takes, no sync key, no logins, no record, no marks) and its processes were
// ended, its entry kept. A key's removal cut alone is settled by a listing as a key's: the user ended, its
// other keys and what the door kept for it staying. The cuts are built on disk as the removal
// leaves them (every write atomic), the settling runs the real keys scripts with this test's
// devopsy for the end flag, the kill aside.
//
// Not parallel: it sets DEVOPSY_HOME (newRemovalCut).
func TestRemovalCuts(t *testing.T) {
	who := door.UserOf("shop")
	settles := map[string]func(c *removalCut) string{
		"a removal asked again": func(c *removalCut) string {
			d, err := remote.ServerDoor()
			if err != nil {
				t.Fatal(err)
			}
			return fmt.Sprintf("exit %d", removeProjectUser(d, "shop", who, c.entry, c.fakeEnd))
		},
		"a listing of its keys": func(c *removalCut) string { return c.script(remote.KeysReadScript(who, ""), "") },
		"a key's removal": func(c *removalCut) string {
			return c.script(remote.KeysRemoveScript(who, ""), "AAAAC3NzaC1lZDI1NTE5AAAAIPkVz0SeYpQpDNG2uM1BtNSy2LkZ2w3gYBGsgWAIEtxd\n\n")
		},
	}
	for n := 1; n <= len(userRemovalSteps); n++ {
		// Before anything settles it: sshd takes no key of the user's, and an add over it is
		// refused, which settling the removal would undo.
		t.Run(fmt.Sprintf("cut after %s, before it is settled", userRemovalSteps[n-1]), func(t *testing.T) {
			c := newRemovalCut(t)
			c.cutAfter(n)
			var taken bytes.Buffer
			if authorizedKeysOf(&taken, who) != 0 || taken.Len() > 0 {
				t.Errorf("sshd takes %q", taken.String())
			}
			d, err := remote.ServerDoor()
			if err != nil {
				t.Fatal(err)
			}
			had := fileExists(c.entry)
			if code := addProjectUser(d, "shop", who, c.entry, ""); code == 0 || fileExists(c.entry) != had || !fileExists(c.removing) {
				t.Errorf("an add over it (exit %d): its entry %v (was %v), its mark %v", code, fileExists(c.entry), had, fileExists(c.removing))
			}
		})
		for how, settle := range settles {
			t.Run(fmt.Sprintf("cut after %s, then %s", userRemovalSteps[n-1], how), func(t *testing.T) {
				c := newRemovalCut(t)
				c.cutAfter(n)
				out := settle(c)
				// A key's removal finds no key once a removal emptied them, and says so: what
				// counts is what is left.
				if left := c.removedLeft(); len(left) > 0 {
					t.Errorf("left %v:\n%s", left, out)
				}
				// The removal asked again is an operation that went: its start, the user's end, its
				// end ok.
				if ls := activityLines(t, c.host); how == "a removal asked again" &&
					(len(ls) != 3 || ls[2].Kind != activity.KindProjectUserRemove || ls[2].Result != activity.ResultOK || ls[2].For != "shop") {
					t.Errorf("its lines: %+v", ls)
				}
			})
		}
	}
	// A key's removal cut after its key went and before its end: a listing ends the user and
	// leaves the rest, the kept key and what the door kept.
	t.Run("a key's removal cut before its end, then a listing", func(t *testing.T) {
		c := newRemovalCut(t)
		write(t, c.ending, "", 0o600)
		write(t, c.keys, cutKept, 0o600)
		// Meanwhile sshd takes the kept key, never a sync key the removed one could have added.
		var taken bytes.Buffer
		if authorizedKeysOf(&taken, who) != 0 || !strings.Contains(taken.String(), "laptop") || strings.Contains(taken.String(), "sync") {
			t.Errorf("while its end is pending, sshd takes %q", taken.String())
		}
		out := c.script(remote.KeysReadScript(who, ""), "")
		if !strings.Contains(readString(c.ended), who) || fileExists(c.ending) || !remote.KeysLeft(c.keys) || !fileExists(c.logins) || !fileExists(c.record) || !fileExists(c.entry) {
			t.Errorf("ended %q, its end's mark %v, a key left %v, its logins %v, its record %v, its entry %v:\n%s",
				readString(c.ended), fileExists(c.ending), remote.KeysLeft(c.keys), fileExists(c.logins), fileExists(c.record), fileExists(c.entry), out)
		}
	})
}

// destroyDocker is a docker that keeps a server's containers, volumes, networks and images in
// files of its state directory (STATE, written in), as --project-users remove --destroy reads and
// removes them: compose's down by name takes what carries the project's label, a root util
// container's find or rm runs on its bind's source, and a host step's script runs as it is, its
// paths the test's, userdel and id faked in the same bin by the users in STATE/users.
const destroyDocker = `S=STATE
echo "$*" >>"$S/calls"
all="$*"
rows() { awk -F'	' '{ s = "["; for (i = 1; i <= NF; i++) s = s (i > 1 ? "," : "") "\"" $i "\""; print s "]" }' "$S/$1"; }
drop() { awk -F'	' -v col="$2" -v v="$3" '$col != v' "$S/$1" >"$S/$1.tmp" && mv "$S/$1.tmp" "$S/$1"; }
case "$1 ${2:-}" in
  "version "*) exit 0 ;;
  "image inspect") echo "sha256:util $(date -u +%Y-%m-%dT%H:%M:%SZ)"; exit 0 ;;
  "buildx ls") exit 0 ;;
  "buildx "*|"network inspect") exit 1 ;;
  "ps -a")
    case "$*" in
      *label=devopsy.env=*) v=${all##*=}; awk -F'	' -v v="$v" '$3 == v { print $1 }' "$S/containers" ;;
      *label=com.docker.compose.project=*) v=${all##*=}; awk -F'	' -v v="$v" '$2 == v { print $1 }' "$S/containers" ;;
      *) rows containers ;;
    esac ;;
  "ps -aq")
    case "$*" in
      *label=devopsy.env=*) v=${all##*=}; awk -F'	' -v v="$v" '$3 == v { print $1 }' "$S/containers" ;;
      *) v=${all##*=}; awk -F'	' -v v="$v" '$2 == v { print $1 }' "$S/containers" ;;
    esac ;;
  "rm -f") shift 2; for id in "$@"; do drop containers 1 "$id"; done ;;
  "volume ls"|"network ls")
    kind=${1}s
    case "$*" in
      *--filter*) v=${all##*=}; awk -F'	' -v v="$v" '$2 == v { print $1 }' "$S/$kind" ;;
      *) rows "$kind" ;;
    esac ;;
  "compose -p") drop containers 2 "$3"; drop volumes 2 "$3"; drop networks 2 "$3" ;;
  "image ls") cat "$S/images" ;;
  "image rm")
    if grep -qxF "$3" "$S/inuse" 2>/dev/null; then echo "image is in use" >&2; exit 1; fi
    awk -v v="$3" '$2 != v' "$S/images" >"$S/images.tmp" && mv "$S/images.tmp" "$S/images" ;;
  "run --rm")
    src= rest=
    while [ $# -gt 0 ]; do
      case "$1" in
        -v) src=${2%%:*}; shift ;;
        chroot) shift 3; exec /bin/sh "$@" ;;
        find) exec find "$src" -mindepth 1 -delete ;;
        rm) exec rm -rf "$src/${3#/w/}" ;;
      esac
      shift
    done
    exit 1 ;;
  *) echo "unknown docker $*" >&2; exit 1 ;;
esac
`

// destroyServer is a server a removalCut's project user holds things on, and another
// project's beside them: its release root with the user's tree and their uid claims, its
// containers, volumes and networks, the door's mnts, sealed copies, clones and work
// directories, its images, the user's home and Unix user.
type destroyServer struct {
	root, state, tree, home string
}

// destroyServer gives c's user, shop's, what a destroy removes, and blog what it must leave.
// Its docker, userdel and id are fakes in c's bin.
func (c *removalCut) destroyServer() *destroyServer {
	t := c.t
	t.Helper()
	s := &destroyServer{root: t.TempDir(), state: t.TempDir(), home: filepath.Join(t.TempDir(), "devopsy-shop")}
	s.tree = filepath.Join(s.root, "shop")
	write(t, filepath.Join(c.home, remote.ConfigFile), "releases:\n  root: "+s.root+"\ndoor:\n  space: "+c.space+"\n", 0o600)
	write(t, c.entry, "project: shop\ntree: "+s.tree+"\n", 0o600)
	for _, o := range []uids.Owner{{Project: "shop", Env: "prod"}, {Project: "blog", Env: "prod"}} {
		if _, _, err := uids.StoreAt(s.root).LookupPair(o); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(s.tree, "prod", "shared", "db"), "data\n", 0o600)
	write(t, filepath.Join(s.root, "blog", "prod", "shared", "db"), "data\n", 0o600)
	write(t, filepath.Join(s.home, ".profile"), "\n", 0o600)
	write(t, filepath.Join(s.state, "users", "devopsy-shop"), "", 0o600)
	write(t, filepath.Join(s.state, "containers"), "c1\tshop-prod\t\tdevopsy-shop\tshop-prod-web-1\nc2\t\tshop-prod\t\tdevopsy-util-shop-prod-1\nc3\tblog-prod\t\tdevopsy-blog\tblog-prod-web-1\n", 0o600)
	write(t, filepath.Join(s.state, "volumes"), "shop-prod_db\tshop-prod\nblog-prod_db\tblog-prod\n", 0o600)
	write(t, filepath.Join(s.state, "networks"), "shop-prod_default\tshop-prod\nblog-prod_default\tblog-prod\n", 0o600)
	write(t, filepath.Join(s.state, "images"), "sha256:a busybox:devopsy-shop-prod-20261112000000 1MB\n"+
		"sha256:b "+images.ClaimHold("busybox", "shop", "sha256:0123456789abcdef")+" 1MB\n"+
		"sha256:c "+images.DoorBuild("shop-prod", "web")+":latest 2MB\n"+
		"sha256:d busybox:devopsy-blog-prod-20261112000000 1MB\nsha256:e busybox:1.37 1MB\n", 0o600)
	// An mnt with no claim (a first release cut in its upload) is the project's too.
	for _, d := range []string{"mnt/shop-prod/db", "mnt/shop-stage", "mnt/blog-prod/db", "sealed/shop/x", "clones/shop/y", "work/shop-1/z", "sealed/blog/x", "work/blog-1/z"} {
		write(t, filepath.Join(c.space, d, "f"), "\n", 0o600)
	}
	fakes := map[string]string{
		"docker":  strings.ReplaceAll(destroyDocker, "STATE", s.state),
		"userdel": `[ "$1" = -r ] && rm -f ` + s.state + `/users/"$2"`,
		"id": `case "$1" in
  -nG) if [ -n "${2:-}" ]; then echo "$2 ` + remote.DoorGroup + `"; else echo devopsy; fi ;;
  -u) if [ -z "${2:-}" ]; then /usr/bin/id -u; elif [ -e ` + s.state + `/users/"$2" ]; then echo 59999; else exit 1; fi ;;
  *) exit 1 ;;
esac`,
	}
	for name, body := range fakes {
		if err := testfile.Write(filepath.Join(c.bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

// env is what devopsy's binary runs with on c's server: its config, its host and its fakes.
func (c *removalCut) env() []string {
	return []string{"DEVOPSY_HOME=" + c.home, "PATH=" + c.bin + ":/usr/bin:/bin", remote.HostRootEnv + "=" + c.host}
}

// ends are the ends of kind in c's activity log, in order.
func (c *removalCut) ends(kind string) []activity.Line {
	var out []activity.Line
	for _, l := range activityLines(c.t, c.host) {
		if l.Kind == kind && l.Phase == activity.PhaseEnd {
			out = append(out, l)
		}
	}
	return out
}

// destroy runs the user's destroy on s as the server's step does, cut after step stopAfter
// (0 for none), its end c's and its user looked up in s's users.
func (c *removalCut) destroy(s *destroyServer, stopAfter int) int {
	c.t.Helper()
	return c.destroyEnding(s, stopAfter, c.fakeEnd)
}

// destroyEnding is destroy with end as the user's end.
func (c *removalCut) destroyEnding(s *destroyServer, stopAfter int, end func(string) error) int {
	c.t.Helper()
	x := c.newDestroy(s)
	x.end, x.stopAfter = end, stopAfter
	return x.runOp()
}

// newDestroy is shop's destroy on s as the server's step makes it, its user's end faked
// (fakeEnd) and its user looked up in s.
func (c *removalCut) newDestroy(s *destroyServer) *userDestroy {
	c.t.Helper()
	d, err := remote.ServerDoor()
	if err != nil {
		c.t.Fatal(err)
	}
	x := newUserDestroy(d, "shop", "devopsy-shop", c.entry, s.root)
	x.end = c.fakeEnd
	x.lookup = func(who string) (*user.User, error) {
		if !fileExists(filepath.Join(s.state, "users", who)) {
			return nil, user.UnknownUserError(who)
		}
		return &user.User{Username: who, Uid: "59999", Gid: "59999", HomeDir: s.home}, nil
	}
	// Every user of s's is in the project users' group, as its id says.
	x.projectUser = func(string) bool { return true }
	return x
}

// destroyInterrupted runs shop's destroy on s, an interrupt (SIGINT to this process, which the
// destroy has caught) coming during its user's end, in its first step, once its marks are
// written and its keys dropped: the end returns what ended gives only once the destroy took the
// interrupt (its context ended), as one that comes during a removal's docker call is taken. Its
// exit.
func (c *removalCut) destroyInterrupted(s *destroyServer, ended func(who string) error) int {
	c.t.Helper()
	// This test's own channel too, so the signal is never Go's default (the test binary's exit).
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT)
	defer signal.Stop(sigs)
	x := c.newDestroy(s)
	x.end = func(who string) error {
		_ = syscall.Kill(os.Getpid(), syscall.SIGINT)
		select {
		case <-x.ctx.Done():
		case <-time.After(startWait):
			c.t.Error("the destroy never took the interrupt")
		}
		return ended(who)
	}
	return x.runOp()
}

// destroyedLeft is what a destroyed user still has, or another project lost: nil once its
// destroy is done.
func (c *removalCut) destroyedLeft(s *destroyServer) []string {
	var left []string
	if strings.Contains(readString(door.LiveUsersOf(filepath.Dir(filepath.Dir(c.id)))), "devopsy-shop") {
		left = append(left, "its line in the live users' list")
	}
	if fileExists(door.GenerationsOf(filepath.Dir(filepath.Dir(c.id)), "shop")) {
		left = append(left, "the record of its starts")
	}
	for name, f := range map[string]string{"its entry": c.entry, "its id": c.id, "its sync keys": c.syncKeys, "its logins": c.logins, "its record": c.record,
		"its end's mark": c.ending, "its removal's mark": c.removing, "its destroy's mark": c.destroying,
		"its reads' lock": doorReadLockOf(turnsUnder(filepath.Dir(filepath.Dir(c.id)), "00000000000000aa")),
		"its keys' lock":  filepath.Join(filepath.Dir(c.keys), ".devopsy-shop.lock"), "its sync keys' lock": filepath.Join(filepath.Dir(c.syncKeys), ".devopsy-shop.lock"),
		"its tree": s.tree, "its home": s.home, "its Unix user": filepath.Join(s.state, "users", "devopsy-shop"),
		"its mnt": filepath.Join(c.space, "mnt", "shop-prod"), "its mnt with no claim": filepath.Join(c.space, "mnt", "shop-stage"),
		"its sealed copies": filepath.Join(c.space, "sealed", "shop"), "its clones": filepath.Join(c.space, "clones", "shop"), "its work": filepath.Join(c.space, "work", "shop-1")} {
		if _, err := os.Lstat(f); err == nil {
			left = append(left, name)
		}
	}
	if claims, err := uids.StoreAt(s.root).ListOf("shop"); err != nil || len(claims) > 0 {
		left = append(left, fmt.Sprintf("its claims %v %v", claims, err))
	}
	for _, f := range []string{"containers", "volumes", "networks", "images"} {
		data := readString(filepath.Join(s.state, f))
		for _, l := range strings.Split(data, "\n") {
			if strings.Contains(l, "shop") {
				left = append(left, f+": "+l)
			}
		}
		if !strings.Contains(data, "blog") {
			left = append(left, "blog's "+f+" gone")
		}
	}
	var taken bytes.Buffer
	if authorizedKeysOf(&taken, "devopsy-shop") != 0 || strings.Contains(taken.String(), "ssh-") {
		left = append(left, "keys sshd takes")
	}
	for _, f := range []string{filepath.Join(s.root, "blog", "prod", "shared", "db"), filepath.Join(c.space, "mnt", "blog-prod", "db"), filepath.Join(c.space, "sealed", "blog"), filepath.Join(c.space, "work", "blog-1")} {
		if !fileExists(f) {
			left = append(left, "blog's "+f+" gone")
		}
	}
	if claims, _ := uids.StoreAt(s.root).ListOf("blog"); len(claims) != 2 {
		left = append(left, fmt.Sprintf("blog's claims %v", claims))
	}
	return left
}

// A project user's destroy cut after any of its steps (each stands alone) is finished by the
// same command run again: once it is, nothing of the user's is left (its entry and marks, its
// keys and their locks, its claims, what is under its names, its mnts, images and door directories, its tree,
// home and Unix user), and nothing of another project's is gone. Until then its mark holds the
// user: sshd takes no key of its, the keys' scripts refuse it (a listing would settle the
// removal's marks under it, a key added let it in), and add and a plain removal refuse, naming
// the destroy. A cut between the entry's removal and its mark's is settled by a run that checks
// what is left (afterEntry).
//
// Not parallel: it sets DEVOPSY_HOME and PATH (newRemovalCut, t.Setenv), which the destroy's
// in-process run reads, cut after a step.
func TestRemovalCutsOfADestroy(t *testing.T) {
	who := door.UserOf("shop")
	for n := 1; n < len(userDestroySteps); n++ {
		t.Run("cut after "+userDestroySteps[n-1], func(t *testing.T) {
			c := newRemovalCut(t)
			s := c.destroyServer()
			t.Setenv("PATH", c.bin+":/usr/bin:/bin")
			if code := c.destroy(s, n); code == 0 {
				t.Fatal("a cut destroy passed")
			}
			var taken bytes.Buffer
			if authorizedKeysOf(&taken, who) != 0 || taken.Len() > 0 {
				t.Errorf("sshd takes %q", taken.String())
			}
			// The add refuses for the mark, before anything, its tools' check included: a host
			// without sudo or setfacl would refuse it for those. Its fix runs the destroy again by
			// the session's server.
			if out, code := runDevopsy(t, t.TempDir(), append(c.env(), remote.ServerEnv+"=vm1:"), remote.ProjectUsersFlag, "add", "shop"); code == 0 || !strings.Contains(out, "the destroy of shop's project user did not complete") ||
				!strings.Contains(out, "devopsy: | $ devopsy @vm1: --project-users remove shop --destroy\n") {
				t.Errorf("an add over a destroy (%d):\n%s", code, out)
			}
			d, _ := remote.ServerDoor()
			if code := removeProjectUser(d, "shop", who, c.entry, c.fakeEnd); code == 0 {
				t.Error("a plain removal over a destroy passed")
			}
			// Both refused, each its line.
			if a, r := c.ends(activity.KindProjectUserAdd), c.ends(activity.KindProjectUserRemove); len(a) != 1 || a[0].Result != activity.ResultRefused ||
				len(r) != 1 || r[0].Result != activity.ResultRefused {
				t.Errorf("the add's ends %+v, the removal's %+v", a, r)
			}
			if n == 1 {
				// Its fix offers the destroy by the server's address, by its placeholder without one.
				for name, c2 := range map[string]struct{ script, server string }{"a listing": {remote.KeysReadScript(who, "vm1:"), "vm1:"}, "a key's add": {remote.KeysAddScript(who, ""), "{server}:"}} {
					out := c.script(c2.script, cutKept)
					if !strings.Contains(out, "--destroy of "+who+"'s did not complete") || !strings.Contains(out, "run the destroy again") || !fileExists(c.destroying) || remote.KeysLeft(c.keys) ||
						!strings.Contains(out, "devopsy: | $ devopsy @"+c2.server+" --project-users remove shop --destroy\n") {
						t.Errorf("%s of its keys over a destroy:\n%s", name, out)
					}
				}
			}
			if code := c.destroy(s, 0); code != 0 {
				t.Errorf("run again: exit %d", code)
			}
			if left := c.destroyedLeft(s); len(left) > 0 {
				t.Errorf("left %v\n%s", left, readString(filepath.Join(s.state, "calls")))
			}
			// The cut destroy's end, written by the sweep of the run again, says the steps that
			// went; the run again's says it went.
			if ends := c.ends(activity.KindProjectUserDestroy); len(ends) != 2 || ends[0].Result != activity.ResultCut || !slices.Equal(ends[0].Changed, userDestroySteps[:n]) ||
				ends[1].Result != activity.ResultOK {
				t.Errorf("the destroy's ends %+v", ends)
			}
		})
	}
	t.Run("cut after the entry's removal", func(t *testing.T) {
		c := newRemovalCut(t)
		s := c.destroyServer()
		t.Setenv("PATH", c.bin+":/usr/bin:/bin")
		if code := c.destroy(s, len(userDestroySteps)-1); code == 0 {
			t.Fatal("a cut destroy passed")
		}
		if err := os.Remove(c.entry); err != nil {
			t.Fatal(err)
		}
		// Cut after the keys' lock went too: the run again takes the sync keys' alone.
		if err := os.Remove(filepath.Join(filepath.Dir(c.keys), ".devopsy-shop.lock")); err != nil {
			t.Fatal(err)
		}
		if code := c.destroy(s, 0); code != 0 {
			t.Errorf("run again: exit %d", code)
		}
		if left := c.destroyedLeft(s); len(left) > 0 {
			t.Errorf("left %v", left)
		}
	})
}

// A destroy interrupted (a Ctrl-C, a TERM, the session gone) stops at its next check, exit 130:
// interrupted in its removal, once its user's end returned, it stops before what the door kept,
// the rest staying (the user's home, its containers), its end failed in that step with no step
// done but the removal's parts that went, its mark first, whose line never says nothing changed,
// and its mark holds the user until the destroy run again goes on from what is left and ends ok.
//
// Not parallel: it sets DEVOPSY_HOME, PATH and the host's root (newRemovalCut, t.Setenv), and
// sends this process SIGINT while the destroy has it caught.
func TestDestroyStopsAtAnInterrupt(t *testing.T) {
	c := newRemovalCut(t)
	s := c.destroyServer()
	t.Setenv("PATH", c.bin+":/usr/bin:/bin")
	// The interrupt comes during the first step, the user's end.
	code := c.destroyInterrupted(s, c.fakeEnd)
	containers := func() bool { return strings.Contains(readString(filepath.Join(s.state, "containers")), "shop-prod") }
	if code != 130 || !fileExists(s.home) || !containers() || !fileExists(c.destroying) || remote.KeysLeft(c.keys) {
		t.Errorf("an interrupted destroy (exit %d): its home there %v, its containers there %v, its mark there %v, its keys there %v", code, fileExists(s.home), containers(), fileExists(c.destroying), remote.KeysLeft(c.keys))
	}
	if code := c.destroy(s, 0); code != 0 {
		t.Errorf("run again: exit %d", code)
	}
	if left := c.destroyedLeft(s); len(left) > 0 {
		t.Errorf("left %v", left)
	}
	ends := c.ends(activity.KindProjectUserDestroy)
	if len(ends) != 2 || ends[0].Result != activity.ResultFailed || *ends[0].Exit != 130 ||
		ends[0].Step != "removal" || !slices.Equal(ends[0].Changed, []string{activity.PartMarks, activity.PartKeys, activity.PartProcesses}) || ends[1].Result != activity.ResultOK {
		t.Errorf("its ends %+v", ends)
	}
	// The words are what this checks: the line of a run that wrote its mark and dropped the
	// user's keys.
	if len(ends) > 0 && strings.Contains(ends[0].Msg, "nothing changed") {
		t.Errorf("a destroy that dropped its user's keys and wrote its mark says nothing changed: %q", ends[0].Msg)
	}
}

// A destroy whose step fails as the interrupt comes (a Ctrl-C at a terminal on the server and
// systemd's TERM of a session both reach the docker it runs, which fails then) is interrupted,
// exit 130 and so written, never that step's own failure, and run again it goes on from what is
// left and ends ok.
//
// Not parallel: it sets DEVOPSY_HOME, PATH and the host's root (newRemovalCut, t.Setenv), and
// sends this process SIGINT while the destroy has it caught.
func TestDestroyStepEndedByItsInterruptIsInterrupted(t *testing.T) {
	c := newRemovalCut(t)
	s := c.destroyServer()
	t.Setenv("PATH", c.bin+":/usr/bin:/bin")
	// The user's end fails as its docker, ended by the same signal, makes it fail.
	code := c.destroyInterrupted(s, func(string) error { return errors.New("docker kill: signal: interrupt") })
	ends := c.ends(activity.KindProjectUserDestroy)
	if len(ends) != 1 || ends[0].Result != activity.ResultFailed || ends[0].Exit == nil {
		t.Fatalf("its ends %+v", ends)
	}
	if code != 130 || *ends[0].Exit != 130 {
		t.Errorf("a destroy whose step the interrupt ended exits %d, its line's exit %d: want 130, an interrupt's", code, *ends[0].Exit)
	}
	if code := c.destroy(s, 0); code != 0 {
		t.Errorf("run again: exit %d", code)
	}
	if left := c.destroyedLeft(s); len(left) > 0 {
		t.Errorf("left %v", left)
	}
}

// A destroy that ends before its first change (its keys' lock not opened) wrote no mark, its
// user's keys all there, its end failed with nothing in its changed, and what it says claims
// no mark holding the user.
func TestDestroyEndedBeforeItsFirstChangeClaimsNoMark(t *testing.T) {
	t.Parallel()
	c := newRemovalCutIn(t, t.TempDir())
	c.destroyServer()
	if err := os.MkdirAll(keysLockFile(c.keys), 0o700); err != nil {
		t.Fatal(err)
	}
	out, code := runDevopsy(t, t.TempDir(), c.env(), remote.ProjectUsersFlag, "remove", "shop", "--destroy")
	if code == 0 || fileExists(c.destroying) || fileExists(c.removing) || !remote.KeysLeft(c.keys) {
		t.Fatalf("the destroy (exit %d): its mark there %v, its removal's %v, its keys there %v:\n%s", code, fileExists(c.destroying), fileExists(c.removing), remote.KeysLeft(c.keys), out)
	}
	ends := c.ends(activity.KindProjectUserDestroy)
	if len(ends) != 1 || ends[0].Result != activity.ResultFailed || len(ends[0].Changed) != 0 {
		t.Fatalf("its ends %+v", ends)
	}
	// The words are what this checks: what the operator is told holds the user.
	if strings.Contains(out, "mark holds") {
		t.Errorf("a destroy that wrote no mark says its mark holds the user:\n%s", out)
	}
}

// A destroy cut inside its first step once its mark is written (a kill while it ends the
// user's processes) leaves a record whose cut line claims the destroy's mark holds the user.
//
// Not parallel: it sets DEVOPSY_HOME, PATH and the host's root (newRemovalCut, t.Setenv), which
// the destroy's in-process run and the sweep read.
func TestDestroyCutInItsRemovalClaimsItsMark(t *testing.T) {
	c := newRemovalCut(t)
	s := c.destroyServer()
	t.Setenv("PATH", c.bin+":/usr/bin:/bin")
	x := c.newDestroy(s)
	// Cut while it ends the user's processes: its record let go with no end, as a kill leaves
	// it, and nothing more of the run.
	x.end = func(string) error {
		x.op.abandon()
		runtime.Goexit()
		return nil
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		x.runOp()
	}()
	select {
	case <-done:
	case <-time.After(startWait):
		t.Fatal("the destroy never reached its end")
	}
	if !fileExists(c.destroying) {
		t.Fatal("the destroy wrote no mark before its end")
	}
	sweepServer(false)
	ends := c.ends(activity.KindProjectUserDestroy)
	if len(ends) != 1 || ends[0].Result != activity.ResultCut {
		t.Fatalf("its ends %+v", ends)
	}
	if !strings.Contains(ends[0].Msg, "the destroy's mark holds the user") {
		t.Errorf("a destroy cut with its mark written says no mark holds the user: %q", ends[0].Msg)
	}
}

// A destroy interrupted while it waits for the server's images (its images step) stops there,
// exit 130, failed in that step, never waiting on to the end of that wait.
//
// Not parallel: it sets DEVOPSY_HOME, PATH and the host's root (newRemovalCut, t.Setenv), and
// sends this process SIGINT while the destroy has it caught.
func TestDestroyStopsInItsImagesWait(t *testing.T) {
	c := newRemovalCut(t)
	s := c.destroyServer()
	t.Setenv("PATH", c.bin+":/usr/bin:/bin")
	// This test's own channel too, so the signal is never Go's default (the test binary's exit).
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT)
	defer signal.Stop(sigs)
	// Another holds the server's images.
	lock, err := os.OpenFile(filepath.Join(s.root, remote.ImagesLock), os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	done := make(chan int, 1)
	go func() { done <- c.destroy(s, 0) }()
	// Its steps before the images went: it waits for the server's images.
	record := filepath.Join(serverRecords(), activity.RecordName(activity.KindProjectUserDestroy, os.Getpid()))
	for start := time.Now(); ; time.Sleep(50 * time.Millisecond) {
		if l, ok := activity.ReadRecord(record); ok && slices.Contains(l.Changed, "the project's claims") {
			break
		}
		if time.Since(start) > startWait {
			t.Fatal("the destroy never reached its images")
		}
	}
	_ = syscall.Kill(os.Getpid(), syscall.SIGINT)
	select {
	case <-sigs:
	case <-time.After(startWait):
		t.Fatal("the interrupt never came")
	}
	var code int
	select {
	case code = <-done:
	case <-time.After(5 * time.Second):
		t.Errorf("a destroy interrupted in its wait for the server's images waits on")
		if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
			t.Fatal(err)
		}
		select {
		case code = <-done:
		case <-time.After(startWait):
			t.Fatal("the destroy never ended")
		}
	}
	if ends := c.ends(activity.KindProjectUserDestroy); code != 130 || len(ends) != 1 || ends[0].Result != activity.ResultFailed || ends[0].Step != "images" {
		t.Errorf("an interrupted destroy (exit %d), its ends %+v", code, ends)
	}
}

// A removal or a destroy interrupted once its keys were dropped, while its user's end waits for
// the sync keys' lock, still ends the user (its processes, its sync keys) once that lock is
// free, then stops, exit 130, its marks kept; a removal offers itself run again by its
// command, and a destroy's fixes are its own, never a plain removal, which its mark refuses.
func TestRemovalEndsItsUserPastAnInterrupt(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"remove", "shop"}, {"remove", "shop", "--destroy"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			t.Parallel()
			c := newRemovalCutIn(t, t.TempDir())
			c.destroyServer()
			// Another edit of the user's sync keys holds their lock: the removal's end waits for it.
			lock, err := os.OpenFile(keysLockFile(c.syncKeys), os.O_CREATE|os.O_WRONLY, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
				t.Fatal(err)
			}
			said := filepath.Join(t.TempDir(), "said")
			f, err := os.Create(said)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			cmd := exec.Command(binary, append([]string{remote.ProjectUsersFlag}, args...)...)
			cmd.Dir = t.TempDir()
			cmd.Env = append(c.env(), "HOME="+t.TempDir(), "DEVOPSY_VERBOSE=1")
			cmd.Stderr = f
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = cmd.Process.Kill() }()
			done := make(chan struct{})
			go func() { _ = cmd.Wait(); close(done) }()
			waitText(t, said, "waiting for "+remote.KeysHeld(remote.UserSyncKeysName("devopsy-shop")), "the end's wait for the sync keys' lock")
			_ = cmd.Process.Signal(syscall.SIGTERM)
			waitText(t, said, "debug: interrupted by terminated", "the interrupt taken")
			if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
				t.Fatal(err)
			}
			select {
			case <-done:
			case <-time.After(startWait):
				t.Fatalf("it never ended:\n%s", readString(said))
			}
			ended := slices.ContainsFunc(activityLines(t, c.host), func(l activity.Line) bool { return l.Kind == activity.KindProjectUserEnded })
			if code := cmd.ProcessState.ExitCode(); code != 130 || remote.KeysLeft(c.keys) || !ended || fileExists(c.syncKeys) {
				t.Fatalf("interrupted once its keys were dropped (exit %d): its keys there %v, its user ended %v, its sync keys there %v:\n%s",
					code, remote.KeysLeft(c.keys), ended, fileExists(c.syncKeys), readString(said))
			}
			// A removal offers itself run again, by its command; a destroy never offers a plain
			// removal, which its mark refuses.
			offersRemoval := strings.Contains(readString(said), "--project-users remove shop\n")
			if offersRemoval != (len(args) == 2) {
				t.Errorf("%s interrupted offers the removal run again %v:\n%s", args, offersRemoval, readString(said))
			}
		})
	}
}

// A removal's end names its keys only once they are dropped: one whose mark cannot be written
// fails with the keys there, its end naming none of its parts.
//
// Not parallel: it sets DEVOPSY_HOME (t.Setenv), where the user's keys are, and the host's root,
// where its activity log is.
func TestRemovalNamesItsKeysOnlyOnceDropped(t *testing.T) {
	home, host := t.TempDir(), t.TempDir()
	t.Setenv("DEVOPSY_HOME", home)
	t.Setenv(remote.HostRootEnv, host)
	write(t, filepath.Join(home, setup.RecordFile), "devopsy: 0.1.0\n", 0o600)
	write(t, filepath.Join(host, activity.Path), "", 0o640)
	who := "devopsy-shop"
	entry := filepath.Join(t.TempDir(), who+".yaml")
	write(t, entry, "project: shop\n", 0o600)
	keys := remote.DoorKeysFile(who)
	write(t, keys, removedUserKey, 0o600)
	// The removal's mark cannot be written: the stretch fails before anything of it went.
	if err := os.MkdirAll(remote.DoorRemovingFile(who), 0o700); err != nil {
		t.Fatal(err)
	}
	if code := removeProjectUser(&remote.Door{Space: t.TempDir()}, "shop", who, entry, func(string) error { return nil }); code == 0 {
		t.Fatal("a removal whose mark did not write passed")
	}
	if !remote.KeysLeft(keys) {
		t.Fatal("the keys went though the stretch failed")
	}
	for _, l := range activityLines(t, host) {
		if l.Kind == activity.KindProjectUserRemove && l.Phase == activity.PhaseEnd && slices.Contains(l.Changed, activity.PartKeys) {
			t.Errorf("its end says its keys dropped, and they are all there: %s", l.Msg)
		}
	}
}

// A project user's lines carry its project's id where the server keeps one, beside its name
// (for), as its keys' lines do (setFor): a removal's start and end.
//
// Not parallel: it sets DEVOPSY_HOME and the host's root (newRemovalCut).
func TestProjectUserLinesCarryTheProjectsID(t *testing.T) {
	c := newRemovalCut(t)
	d, err := remote.ServerDoor()
	if err != nil {
		t.Fatal(err)
	}
	if code := removeProjectUser(d, "shop", "devopsy-shop", c.entry, c.fakeEnd); code != 0 {
		t.Fatalf("the removal: exit %d", code)
	}
	id := strings.TrimSpace(readString(c.id))
	for _, l := range activityLines(t, c.host) {
		if l.Kind == activity.KindProjectUserRemove && (l.For != "shop" || l.Project != id) {
			t.Errorf("its %s line: for %q, project %q, want shop and %s", l.Phase, l.For, l.Project, id)
		}
	}
}

// A removal interrupted while it waits for the keys' lock (another edit of the user's keys)
// ends cancelled, exit 130, once the wait ends, nothing removed: its keys there, no mark; the
// removal run again goes through.
func TestRemovalStopsAtAnInterruptInItsKeysWait(t *testing.T) {
	t.Parallel()
	c := newRemovalCutIn(t, t.TempDir())
	c.destroyServer()
	// Another edit of the user's keys holds their lock.
	lock, err := os.OpenFile(keysLockFile(c.keys), os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	said := filepath.Join(t.TempDir(), "said")
	f, err := os.Create(said)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	cmd := exec.Command(binary, remote.ProjectUsersFlag, "remove", "shop")
	cmd.Dir = t.TempDir()
	cmd.Env = append(c.env(), "HOME="+t.TempDir(), "DEVOPSY_VERBOSE=1")
	cmd.Stderr = f
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// Ended already, but where the test stops before its end.
	defer func() { _ = cmd.Process.Kill() }()
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	waitText(t, said, "waiting for "+remote.KeysHeld(remote.UserKeysName("devopsy-shop")), "the removal's wait for the keys' lock")
	_ = cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-done:
	case <-time.After(startWait):
		t.Fatalf("the interrupt did not end the wait:\n%s", readString(said))
	}
	code, ends := cmd.ProcessState.ExitCode(), c.ends(activity.KindProjectUserRemove)
	if code != 130 || !remote.KeysLeft(c.keys) || fileExists(c.removing) || !strings.Contains(readString(said), "devopsy: error: interrupted: nothing removed\n") {
		t.Errorf("a removal interrupted before anything changed (exit %d): its keys there %v, its mark %v:\n%s",
			code, remote.KeysLeft(c.keys), fileExists(c.removing), readString(said))
	}
	if len(ends) != 1 || ends[0].Result != activity.ResultCancelled {
		t.Errorf("its ends, want one cancelled: %+v", ends)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if out, code := runDevopsy(t, t.TempDir(), c.env(), remote.ProjectUsersFlag, "remove", "shop"); code != 0 || remote.KeysLeft(c.keys) {
		t.Errorf("run again (%d):\n%s", code, out)
	}
	if ends := c.ends(activity.KindProjectUserRemove); len(ends) != 2 || ends[1].Result != activity.ResultOK {
		t.Errorf("its ends after the run again %+v", ends)
	}
}

// A destroy refuses before anything, a rerun too, when a name it found is not the project's (a
// claim env:shop:eu-prod gives shop-eu-prod, which a deploy project shop-eu holds now),
// naming both, when the tree its entry names is not a directory (a disk not mounted, or removed
// by hand), or one its host step does not remove as root (not named for its project), when the
// claims' directory is missing while containers are under its names, and when the release root
// does not read: nothing of the user's or another's is touched, its keys included. Its line is
// refused, a release root that does not read failed, both changing nothing; a listing writes
// none.
func TestUserDestroyRefusesBeforeAnything(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		spoil func(c *removalCut, s *destroyServer)
		says  string
	}{
		"a claim's name another project's": {func(c *removalCut, s *destroyServer) {
			if _, _, err := uids.StoreAt(s.root).LookupPair(uids.Owner{Project: "shop", Env: "eu-prod"}); err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(s.root, "shop-eu", "prod", "x"), "", 0o600)
		}, "shop-eu-prod, a name of shop's claims, is under shop-eu's names now"},
		"the tree not there": {func(c *removalCut, s *destroyServer) {
			if err := os.RemoveAll(s.tree); err != nil {
				t.Fatal(err)
			}
		}, ", the tree devopsy-shop's entry names, is not a directory"},
		"the tree a link": {func(c *removalCut, s *destroyServer) {
			if err := os.RemoveAll(s.tree); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(t.TempDir(), s.tree); err != nil {
				t.Fatal(err)
			}
		}, ", the tree devopsy-shop's entry names, is not a directory"},
		"a tree not named for its project": {func(c *removalCut, s *destroyServer) {
			tree := filepath.Join(t.TempDir(), "site")
			write(t, filepath.Join(tree, "prod", "shared", "db"), "data\n", 0o600)
			write(t, c.entry, "project: shop\ntree: "+tree+"\n", 0o600)
		}, "is not a project's directory"},
		"the claims' directory missing": {func(c *removalCut, s *destroyServer) {
			if err := os.RemoveAll(filepath.Join(s.root, uids.DirName)); err != nil {
				t.Fatal(err)
			}
		}, "is not there, and containers or volumes are under shop's names"},
		"a release root that does not read": {func(c *removalCut, s *destroyServer) {
			write(t, filepath.Join(c.home, remote.ConfigFile), "releases:\n  root: "+filepath.Join(s.root, "gone")+"\ndoor:\n  space: "+c.space+"\n", 0o600)
		}, "the release root, which holds the server's projects, does not read"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRemovalCutIn(t, t.TempDir())
			s := r.destroyServer()
			c.spoil(r, s)
			state := func() string {
				return readString(filepath.Join(s.state, "containers")) + readString(filepath.Join(s.state, "volumes")) + readString(filepath.Join(s.state, "images"))
			}
			before := state()
			for _, args := range [][]string{{"--list"}, {}} {
				out, code := runDevopsy(t, t.TempDir(), r.env(), append([]string{remote.ProjectUsersFlag, "remove", "shop", "--destroy"}, args...)...)
				if code != 1 || !strings.Contains(out, c.says) || !strings.Contains(out, "nothing removed") {
					t.Errorf("%v (%d):\n%s", args, code, out)
				}
			}
			want := activity.ResultRefused
			if name == "a release root that does not read" {
				want = activity.ResultFailed
			}
			if ends := r.ends(activity.KindProjectUserDestroy); len(ends) != 1 || ends[0].Result != want || len(ends[0].Changed) > 0 {
				t.Errorf("its ends %+v, want one %s", ends, want)
			}
			if !remote.KeysLeft(r.keys) || fileExists(r.destroying) || fileExists(r.removing) || !fileExists(r.logins) || !fileExists(s.home) ||
				!fileExists(filepath.Join(r.space, "mnt", "shop-prod", "db", "f")) || state() != before {
				t.Errorf("a refused destroy changed something: keys %v, its mark %v, its logins %v, its data %v", remote.KeysLeft(r.keys), fileExists(r.destroying), fileExists(r.logins),
					fileExists(filepath.Join(r.space, "mnt", "shop-prod", "db", "f")))
			}
		})
	}
}

// A destroy refuses before anything what its host step (remote.DoorUserDeleteScript) would
// refuse only once everything else is gone, every run again stopping there: a home that is a
// link or no directory, and a Unix user of that name outside the project users' group. A home
// that is a directory passes.
func TestUserDestroyRefusesWhatItsHostStepLeaves(t *testing.T) {
	t.Parallel()
	dir := func(t *testing.T, home string) {
		if err := os.Mkdir(home, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for name, c := range map[string]struct {
		home func(t *testing.T, home string)
		// outside makes the Unix user one outside the project users' group.
		outside bool
		passes  bool
	}{
		"a directory": {home: dir, passes: true},
		"a link to a directory": {home: func(t *testing.T, home string) {
			if err := os.Symlink(t.TempDir(), home); err != nil {
				t.Fatal(err)
			}
		}},
		"a file":                          {home: func(t *testing.T, home string) { write(t, home, "", 0o600) }},
		"a user outside the door's group": {home: dir, outside: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			home := filepath.Join(t.TempDir(), "devopsy-shop")
			c.home(t, home)
			x := &userDestroy{d: &remote.Door{Space: t.TempDir()}, project: "shop", who: "devopsy-shop", root: t.TempDir(),
				lookup: func(who string) (*user.User, error) {
					return &user.User{Username: who, Uid: "59999", Gid: "59999", HomeDir: home}, nil
				},
				projectUser: func(string) bool { return !c.outside }}
			err := x.ready(destroyMark{}, false)
			if c.passes && err != nil {
				t.Errorf("refused: %v", err)
			}
			if !c.passes && err == nil {
				t.Error("passed")
			}
		})
	}
}

// A destroy's listing names the project's snapshots it leaves, <root>/<project>, only where the
// user's own config sets a snapshots: root and that is a directory outside the user's home and
// tree, which go with the user; a config that does not read says they may be left; a user gone
// is read nothing of. Its reads are the door's own (--door-read), run by this test's binary as
// the test's user.
func TestUserDestroySaysSnapshotsLeft(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		// config is the user's config, "" for none, ROOT the snapshots' root, HOME its home,
		// TREE its tree.
		config string
		// there is the directory made under ROOT, "" for none.
		there string
		gone  bool
		says  string
	}{
		"a root outside its home and tree": {config: "snapshots:\n  root: ROOT\n", there: "shop/prod", says: "left: shop's snapshots under ROOT/shop, where devopsy-shop's own config keeps them"},
		"a root in its home, by ~":         {config: "snapshots:\n  root: ~/snaps\n", there: "shop/prod"},
		"a root in its tree":               {config: "snapshots:\n  root: TREE/snaps\n", there: "shop/prod"},
		"no root":                          {config: "releases:\n  root: ROOT\n", there: "shop/prod"},
		"no config":                        {there: "shop/prod"},
		"nothing under the root":           {config: "snapshots:\n  root: ROOT\n", there: "blog/prod"},
		"a config that does not read":      {config: "snapshots: [\n", says: "left, perhaps: shop's snapshots: devopsy-shop's own config, which says where they are, did not read"},
		"a root not absolute":              {config: "snapshots:\n  root: snaps\n", says: "left, perhaps: shop's snapshots: devopsy-shop's own config, which says where they are, did not read"},
		"the user gone":                    {config: "snapshots:\n  root: ROOT\n", there: "shop/prod", gone: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			home, root, tree := t.TempDir(), t.TempDir(), t.TempDir()
			fill := strings.NewReplacer("ROOT", root, "HOME", home, "TREE", tree)
			if c.config != "" {
				write(t, remote.UserConfigFileOf(home), fill.Replace(c.config), 0o600)
			}
			if c.there != "" {
				for _, r := range []string{root, filepath.Join(home, "snaps"), filepath.Join(tree, "snaps")} {
					if err := os.MkdirAll(filepath.Join(r, c.there), 0o700); err != nil {
						t.Fatal(err)
					}
				}
			}
			reads := 0
			x := &userDestroy{project: "shop", who: "devopsy-shop",
				lookup: func(who string) (*user.User, error) {
					if c.gone {
						return nil, user.UnknownUserError(who)
					}
					return &user.User{Username: who, Uid: "59999", Gid: "59999", HomeDir: home}, nil
				},
				readAs: func(_ string, args ...string) *exec.Cmd {
					reads++
					return exec.Command(binary, append([]string{doorReadFlag}, args...)...)
				}}
			got := strings.Join(x.snapshotsLeft(home, tree), "\n")
			if want := fill.Replace(c.says); got != want {
				t.Errorf("said %q, want %q", got, want)
			}
			if c.gone && reads > 0 {
				t.Errorf("%d reads as a user gone", reads)
			}
		})
	}
}

// A destroy stops where an image name only the project writes is still used by a container (an
// untag, never -f), holding the user by its mark, and run again once it is not, finishes. A
// user under door: users: is destroyed the same, its mark kept until its admin drops the line,
// which a run after that settles. Its way to run again is the operator's command its session
// carries (remote.CommandEnv), as a remedy, else words: a server named alone carries no
// address to build one from.
func TestUserDestroyStopsAtAnImageInUse(t *testing.T) {
	t.Parallel()
	c := newRemovalCutIn(t, t.TempDir())
	s := c.destroyServer()
	const again = "devopsy @vm1: --project-users remove shop --destroy --yes"
	destroy := func(args ...string) (string, int) {
		return runDevopsy(t, t.TempDir(), append(c.env(), remote.CommandEnv+"="+again), append([]string{remote.ProjectUsersFlag, "remove", "shop", "--destroy"}, args...)...)
	}
	inUse := filepath.Join(s.state, "inuse")
	write(t, inUse, "busybox:devopsy-shop-prod-20261112000000\n", 0o600)
	if out, code := runDevopsy(t, t.TempDir(), c.env(), remote.ProjectUsersFlag, "remove", "shop", "--destroy"); code != 1 || !strings.Contains(out, "once that is fixed, run the destroy again, which goes on from what is left, with the server's address in place of {server}:\ndevopsy: | $ devopsy @{server}: --project-users remove shop --destroy\n") {
		t.Fatalf("an image in use, its way on by the server's placeholder (%d):\n%s", code, out)
	}
	if out, code := destroy(); code != 1 || !strings.Contains(out, "image is in use") || !strings.Contains(out, "the destroy stopped at the images") || !fileExists(c.destroying) || !fileExists(s.tree) ||
		!strings.Contains(out, "run the destroy again, which goes on from what is left:\ndevopsy: | $ "+again+"\n") {
		t.Fatalf("an image in use (%d), its mark %v, the tree %v:\n%s", code, fileExists(c.destroying), fileExists(s.tree), out)
	}
	if err := os.Remove(inUse); err != nil {
		t.Fatal(err)
	}
	// Moved under door: users: in the config, its entry file gone.
	if err := os.Remove(c.entry); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(c.home, remote.ConfigFile)
	write(t, config, readString(config)+"  users:\n    devopsy-shop: {project: shop, tree: "+s.tree+"}\n", 0o600)
	if out, code := destroy(); code != 1 || !strings.Contains(out, "door: users: in "+config+" still names it") || !fileExists(c.destroying) ||
		!strings.Contains(out, "remove it there, then run it again, which removes its mark:\ndevopsy: | $ "+again+"\n") {
		t.Fatalf("a config user's destroy (%d), its mark %v:\n%s", code, fileExists(c.destroying), out)
	}
	write(t, config, "releases:\n  root: "+s.root+"\ndoor:\n  space: "+c.space+"\n", 0o600)
	if out, code := destroy(); code != 0 || fileExists(c.destroying) {
		t.Errorf("its line dropped, run again (%d), its mark %v:\n%s", code, fileExists(c.destroying), out)
	}
	// The binary looks no user up: the home its mark would name stays.
	if err := os.RemoveAll(s.home); err != nil {
		t.Fatal(err)
	}
	if left := c.destroyedLeft(s); len(left) > 0 {
		t.Errorf("left %v", left)
	}
}

// A plain removal of a user under door: users: names its line to drop only when nothing is
// under its names: the line is the one record of them, and dropped first, nothing would
// destroy them any more. Otherwise it names the destroy first.
func TestRemovalOfAConfigUserNamesItsDestroyFirst(t *testing.T) {
	t.Parallel()
	c := newRemovalCutIn(t, t.TempDir())
	s := c.destroyServer()
	if err := os.Remove(c.entry); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(c.home, remote.ConfigFile)
	write(t, config, readString(config)+"  users:\n    devopsy-shop: {project: shop, tree: "+s.tree+"}\n", 0o600)
	out, code := runDevopsy(t, t.TempDir(), c.env(), remote.ProjectUsersFlag, "remove", "shop")
	if code != 1 || !strings.Contains(out, "it still holds what is under its names") || !strings.Contains(out, "run its destroy first, which removes it and what it holds, then drop the line, with the server's address in place of {server}:\ndevopsy: | $ devopsy @{server}: --project-users remove shop --destroy\n") {
		t.Errorf("holding its names (%d):\n%s", code, out)
	}
	if out, code := runDevopsy(t, t.TempDir(), c.env(), remote.ProjectUsersFlag, "remove", "shop", "--destroy"); code != 1 || !strings.Contains(out, "still names it") {
		t.Fatalf("its destroy (%d):\n%s", code, out)
	}
	if err := os.Remove(c.destroying); err != nil {
		t.Fatal(err)
	}
	out, code = runDevopsy(t, t.TempDir(), c.env(), remote.ProjectUsersFlag, "remove", "shop")
	if code != 1 || !strings.Contains(out, "nothing is under its names, and door: users: in "+config+" still names it") {
		t.Errorf("holding nothing (%d):\n%s", code, out)
	}
}

// --project-users remove <project> --destroy lists in a first session what it would remove, by
// the deploy user's own records, with sizes, saying that no destroy: step runs, and asks by the
// project's name, refusing with no terminal and removing nothing; --yes asks nothing and
// removes it all in one session, its outcome its last line.
func TestProjectUsersDestroyAsksFirst(t *testing.T) {
	t.Parallel()
	c := newRemovalCutIn(t, t.TempDir())
	s := c.destroyServer()
	// The session runs the server's devopsy, this one.
	if err := os.Remove(filepath.Join(c.bin, "devopsy")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(binary, filepath.Join(c.bin, "devopsy")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(c.bin, "fakessh"), "#!/bin/sh\nfor a; do s=$a; done\nexec sh -c \"$s\"\n", 0o755)
	env := append(c.env(), "DEVOPSY_SSH_COMMAND="+filepath.Join(c.bin, "fakessh"), "HOME="+t.TempDir())
	out, code := runDevopsy(t, t.TempDir(), env, "@devopsy@server:", "--project-users", "remove", "shop", "--destroy")
	for _, want := range []string{"uid claims\tenv:shop:prod (", "compose names\tshop-prod, shop-stage\n", "under them\t2 containers, 1 volume, 1 network\n",
		"images\t3 names, ", "door's space\t" + filepath.Join(c.space, "sealed", "shop"), "tree\t" + s.tree + " (", "no destroy: step of shop's runs",
		"devopsy: error: nothing removed: no terminal to confirm it on", "$ devopsy @devopsy@server: --project-users remove shop --destroy --yes"} {
		// A key and its value in the report's columns, at any width.
		parts := strings.Split(want, "\t")
		for i := range parts {
			parts[i] = regexp.QuoteMeta(parts[i])
		}
		if !regexp.MustCompile(strings.Join(parts, " +")).MatchString(out) {
			t.Errorf("asked with no terminal (%d), no %q:\n%s", code, want, out)
		}
	}
	if code != 1 || !remote.KeysLeft(c.keys) || fileExists(c.destroying) {
		t.Fatalf("asked with no terminal (%d), something removed: keys %v, its mark %v", code, remote.KeysLeft(c.keys), fileExists(c.destroying))
	}
	// Its outcome ends the run, saying nothing it leaves: the listing alone says that.
	if out, code := runDevopsy(t, t.TempDir(), env, "@devopsy@server:", "--project-users", "remove", "shop", "--destroy", "--yes"); code != 0 || strings.Contains(out, "compose names ") ||
		!strings.HasSuffix(out, "devopsy: removed devopsy-shop with all it held: its environments, data, images, tree, home and Unix user\n") {
		t.Fatalf("--yes (%d):\n%s", code, out)
	}
	// The binary looks no user up: the home its mark would name stays.
	if err := os.RemoveAll(s.home); err != nil {
		t.Fatal(err)
	}
	if left := c.destroyedLeft(s); len(left) > 0 {
		t.Errorf("left %v", left)
	}
}

// The operator's --project-users takes --destroy only after remove <project>, and --yes only
// after it; the server's step takes --list there instead, which only lists. What it refuses
// names the word it does not take, else what it misses ("" where it takes them all).
func TestProjectUsersArgs(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		args        []string
		local, step string
	}{
		{[]string{}, "", ""},
		{[]string{"list"}, "", ""},
		{[]string{"add", "shop"}, "", ""},
		{[]string{"remove", "shop", "--destroy"}, "", ""},
		{[]string{"remove", "shop", "--destroy", "--yes"}, "", "--yes"},
		{[]string{"remove", "shop", "--destroy", "--list"}, "--list", ""},
		{[]string{"add", "shop", "--destroy"}, "--destroy", "--destroy"},
		{[]string{"remove", "shop", "--yes"}, "--yes", "--yes"},
		{[]string{"remove", "Shop", "--destroy"}, "Shop", "Shop"},
		{[]string{"remove", "shop", "--destroy", "--yes", "--list"}, "--list", "--yes"},
		{[]string{"list", "shop"}, "shop", "shop"},
		{[]string{"add"}, "needs <project>", "needs <project>"},
		{[]string{"drop", "shop"}, "drop", "drop"},
	} {
		for step, want := range map[bool]string{false: c.local, true: c.step} {
			got := ""
			if u := projectUsersArgs("--project-users", c.args, step); u != nil {
				got = cmp.Or(u.Word, "needs "+u.Needs)
			}
			if got != want {
				t.Errorf("%v (step %v): %q, want %q", c.args, step, got, want)
			}
		}
	}
}

// A removal killed once its marks were cleared (here in its wait for the live users' list) is
// cut with words that claim no mark holding the user and nothing for a listing of its keys to
// finish: its record learns the marks went as they go.
func TestRemovalCutPastItsMarksClaimsNone(t *testing.T) {
	t.Parallel()
	c := newRemovalCutIn(t, t.TempDir())
	c.destroyServer()
	// Another rewrite of the live users' list holds its lock: the removal waits there, its
	// marks cleared.
	lock, err := os.OpenFile(door.LiveUsersOf(filepath.Join(c.home, "door"))+".lock", os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	said := filepath.Join(t.TempDir(), "said")
	f, err := os.Create(said)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	cmd := exec.Command(binary, remote.ProjectUsersFlag, "remove", "shop")
	cmd.Dir = t.TempDir()
	cmd.Env = append(c.env(), "HOME="+t.TempDir())
	cmd.Stderr = f
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill() }()
	waitText(t, said, "waiting for another rewrite of the live project users' list", "the removal's wait for the live users' list")
	if fileExists(c.removing) || fileExists(c.ending) {
		t.Fatalf("its marks are there in its wait for the live users' list:\n%s", readString(said))
	}
	// Killed as a reboot ends it.
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if out, code := activityWrite(t, c.env(), "sweep", t.TempDir()); code != 0 {
		t.Fatalf("the sweep (%d):\n%s", code, out)
	}
	ends := c.ends(activity.KindProjectUserRemove)
	if len(ends) != 1 || ends[0].Result != activity.ResultCut {
		t.Fatalf("the removal's ends %+v:\n%s", ends, readString(said))
	}
	// The words are what this checks: what a cut line says holds the user.
	if strings.Contains(ends[0].Msg, "marks hold the user") || strings.Contains(ends[0].Msg, "listing of the user's keys") {
		t.Errorf("a removal cut once its marks were cleared says they hold the user: %q", ends[0].Msg)
	}
}

// A destroy cut once its last step removed its mark is cut with words that claim no mark
// holding the user: its record learns the mark went as it goes.
//
// Not parallel: it sets DEVOPSY_HOME, PATH and the host's root (newRemovalCut, t.Setenv), which
// the destroy's in-process run and the sweep read.
func TestDestroyCutPastItsMarkClaimsNone(t *testing.T) {
	c := newRemovalCut(t)
	s := c.destroyServer()
	t.Setenv("PATH", c.bin+":/usr/bin:/bin")
	if code := c.destroy(s, len(userDestroySteps)); code == 0 {
		t.Fatal("a cut destroy passed")
	}
	if fileExists(c.destroying) {
		t.Fatal("the destroy's mark is there after its last step")
	}
	sweepServer(false)
	ends := c.ends(activity.KindProjectUserDestroy)
	if len(ends) != 1 || ends[0].Result != activity.ResultCut {
		t.Fatalf("its ends %+v", ends)
	}
	// The words are what this checks: what a cut line says holds the user.
	if strings.Contains(ends[0].Msg, "mark holds the user") {
		t.Errorf("a destroy cut once its mark went says its mark holds the user: %q", ends[0].Msg)
	}
}

// A destroy of a user under door: users: never records its last step, the entry and the mark,
// as done: the config still names the user and its mark stays, so the step fails, said.
func TestConfigUsersDestroyNamesNoMarkGone(t *testing.T) {
	t.Parallel()
	c := newRemovalCutIn(t, t.TempDir())
	s := c.destroyServer()
	// Under door: users: in the config, with no entry file.
	if err := os.Remove(c.entry); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(c.home, remote.ConfigFile)
	write(t, config, readString(config)+"  users:\n    devopsy-shop: {project: shop, tree: "+s.tree+"}\n", 0o600)
	out, code := runDevopsy(t, t.TempDir(), c.env(), remote.ProjectUsersFlag, "remove", "shop", "--destroy")
	// The setup holds: everything went but its line, the admin's, and its mark with it.
	if code != 1 || !fileExists(c.destroying) || !strings.Contains(readString(config), "devopsy-shop") {
		t.Fatalf("a config user's destroy (%d), its mark there %v:\n%s", code, fileExists(c.destroying), out)
	}
	ends := c.ends(activity.KindProjectUserDestroy)
	if len(ends) != 1 || ends[0].Result != activity.ResultFailed {
		t.Fatalf("its ends, want one failed: %+v", ends)
	}
	if last := userDestroySteps[len(userDestroySteps)-1]; slices.Contains(ends[0].Changed, last) {
		t.Errorf("its end lists %q among the steps done, its mark still there and the config still naming it: %q", last, ends[0].Msg)
	}
}

// A removal that finishes a cut one (its entry gone since) and fails past its marks' clearing
// offers no run again, which would find neither an entry nor a mark and refuse, and claims no
// mark.
func TestFinishingRemovalOffersNoRunThatRefuses(t *testing.T) {
	t.Parallel()
	c := newRemovalCutIn(t, t.TempDir())
	c.destroyServer()
	// A removal cut after its marks, its entry dropped since (its door: users: line gone).
	c.cutAfter(2)
	if err := os.Remove(c.entry); err != nil {
		t.Fatal(err)
	}
	// The live users' list's lock does not open: its rewrite fails.
	lockPath := door.LiveUsersOf(filepath.Join(c.home, "door")) + ".lock"
	if err := os.MkdirAll(lockPath, 0o700); err != nil {
		t.Fatal(err)
	}
	out, code := runDevopsy(t, t.TempDir(), c.env(), remote.ProjectUsersFlag, "remove", "shop")
	if code == 0 || fileExists(c.removing) {
		t.Fatalf("the finishing removal (%d), its mark there %v:\n%s", code, fileExists(c.removing), out)
	}
	// The words are what this checks: the run it offers, which would refuse.
	if strings.Contains(out, "--project-users remove shop\n") || strings.Contains(out, "marks hold") {
		t.Errorf("a finishing removal past its marks, its entry gone, offers a run again or claims a mark:\n%s", out)
	}
	// Run again, it refuses: nothing is left for it to finish.
	if out, code := runDevopsy(t, t.TempDir(), c.env(), remote.ProjectUsersFlag, "remove", "shop"); code == 0 || !strings.Contains(out, "no project user for shop here") {
		t.Errorf("the removal run again (%d):\n%s", code, out)
	}
}

// A destroy whose last step fails once the project's id went (its entry's removal refused, the
// second of that step's removals) is finished by the same command run again, and nothing of
// the user's is left then, its reads' lock included: the lock goes with no live user, never by
// the id, which the run again no longer finds.
//
// Not parallel: it sets DEVOPSY_HOME and PATH (newRemovalCut, t.Setenv), which the destroy's
// in-process run reads.
func TestDestroyFailedPastItsIdLeavesNothingRunAgain(t *testing.T) {
	c := newRemovalCut(t)
	s := c.destroyServer()
	t.Setenv("PATH", c.bin+":/usr/bin:/bin")
	// The entries' directory takes no change: the entry's removal fails, in the last step.
	users := filepath.Dir(c.entry)
	if err := os.Chmod(users, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(users, 0o755) })
	code := c.destroy(s, 0)
	if err := os.Chmod(users, 0o755); err != nil {
		t.Fatal(err)
	}
	if code == 0 {
		t.Log("root removes a file from a directory of any mode: the case is not checked")
		return
	}
	if ends := c.ends(activity.KindProjectUserDestroy); len(ends) != 1 || ends[0].Step != userDestroyStepIDs[len(userDestroyStepIDs)-1] {
		t.Fatalf("the destroy did not fail in its last step: %+v", ends)
	}
	if code := c.destroy(s, 0); code != 0 {
		t.Errorf("run again: exit %d", code)
	}
	if left := c.destroyedLeft(s); len(left) > 0 {
		t.Errorf("left %v", left)
	}
}
