package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/cli"
)

// A release gives its owned entries to their owners right after its
// switch, before the run step: a missing entry made 0755, every entry
// scanned whole (chown -h, batched, never through a link) in a util
// container of its own that mounts that entry alone, without a network
// (review of 2026-10-23, round 2: one container mounted all of mnt, so a
// directory the app swapped for a link during the scan could lead chown
// into another entry).
// A child's first sync rsyncs into an entry the child owns as its owner
// (--chown), from the child's labels only.
func TestMntOwnersRelease(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	config := filepath.Join(s.dot, "config.yaml")
	write(t, config, strings.Replace(readString(config), "  release: deploy\n", "  release: deploy\n  rollback: deploy\n", 1), 0o644)
	// The run step runs a plain up, as the templates' deploy does: in a
	// release on a server it reads no labels (a rollback's below).
	compose := filepath.Join(s.dot, "compose.yaml")
	write(t, compose, readString(compose)+"    labels: [devopsy.mnt.owner=10001:10001]\n", 0o644)
	deploy := filepath.Join(s.dot, "commands", "deploy")
	write(t, deploy, readString(deploy)+"exec devopsy up -d\n", 0o755)
	// Leftovers of an owners' step a devopsy killed outright left go
	// first, this project's only, and so does one under the very name
	// this one's would take (its pid reused: docker run would refuse
	// the name). Review of 2026-10-23, round 3.
	write(t, s.log+".shop-prod", "FAKE_APP_OWNER=10001:10001 FAKE_APP_MOUNT2=/cache FAKE_SAME_NAME=1 FAKE_LEFT='devopsy-owners-shop-prod-99-0:shop-prod:owners devopsy-owners-shop-prod-1-99-0:shop-prod-1:owners devopsy-owners-shop-prod-eu-9-0:shop-prod-eu:owners'\n", 0o644)
	if err := os.MkdirAll(filepath.Join(s.mnt("prod"), "storage"), 0o700); err != nil {
		t.Fatal(err)
	}
	out, code := s.run(nil, "@prod", "--release")
	docker, _ := s.logs()
	if !strings.Contains(docker, "rm -f devopsy-owners-shop-prod-99-0\n") || strings.Contains(docker, "-1-99-0") || strings.Contains(docker, "-eu-9-0") {
		t.Errorf("an owners' step's leftovers:\n%s", docker)
	}
	// Before it scans: the leftover may still chown.
	if rm, scan := strings.Index(docker, "rm -f devopsy-owners-shop-prod-99-0\n"), strings.Index(docker, "run --rm --name devopsy-owners-shop-prod-"); scan < 0 || rm > scan {
		t.Errorf("an owners' step's leftover removed after the scan started (%d, %d):\n%s", rm, scan, docker)
	}
	if m := regexp.MustCompile(`rm -f (devopsy-owners-shop-prod-[0-9]+-1)\n`).FindStringSubmatchIndex(docker); m == nil || !strings.Contains(docker[m[1]:], "run --rm --name "+docker[m[2]:m[3]]+" ") {
		t.Errorf("a leftover under the owners' container's own name not removed before it runs:\n%s", docker)
	}
	write(t, s.log+".shop-prod", "FAKE_APP_OWNER=10001:10001 FAKE_APP_MOUNT2=/cache\n", 0o644)
	// Each entry said as its container starts giving, none that is its owner's already.
	if out, code := s.run([]string{"FAKE_OWNED=1"}, "@prod", "--release"); code != 0 || strings.Contains(out, "giving mnt/") {
		t.Errorf("a release onto entries their owner's already says them (%d):\n%s", code, out)
	}
	switched, giving, storage, deployed := strings.Index(out, "current is now"), strings.Index(out, "devopsy: giving mnt/cache to 10001:10001\n"), strings.Index(out, "devopsy: giving mnt/storage to 10001:10001\n"), strings.Index(out, "deploy in shop-prod")
	if code != 0 || switched < 0 || giving < switched || storage < giving || deployed < storage {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	for _, want := range []string{
		"run --rm --name devopsy-owners-shop-prod-", " --network none --mount type=bind,source=" + s.mnt("prod") + "/cache,target=/mnt/cache devopsy.internal/util:5 sh -c set -eu\n",
		`find "/mnt/$1" -ignore_readdir_race \( -type f -o -type d -o -type l \) \( ! -user "${2%%:*}" -o ! -group "${2#*:}" \) -exec chown -h "$2" {} +`, "chown_entry \"$1\" \"$2\"\n sh cache 10001:10001\n",
		"-1 --label devopsy.env=shop-prod --label devopsy.task=owners --network none --mount type=bind,source=" + s.mnt("prod") + "/storage,target=/mnt/storage devopsy.internal/util:5 sh -c set -eu\n", "chown_entry \"$1\" \"$2\"\n sh storage 10001:10001\n",
	} {
		if !strings.Contains(docker, want) {
			t.Errorf("missing %q in:\n%s", want, docker)
		}
	}
	if strings.Contains(docker, ":/mnt devopsy-util") && strings.Contains(docker, "devopsy-owners-") {
		t.Errorf("an owners' container mounts all of mnt:\n%s", docker)
	}
	// The missing entry made 0755, whatever the umask; one there left as
	// it is, for the container to give away.
	for e, mode := range map[string]os.FileMode{"cache": 0o755, "storage": 0o700} {
		if fi, err := os.Lstat(filepath.Join(s.mnt("prod"), e)); err != nil || !fi.IsDir() || fi.Mode().Perm() != mode {
			t.Errorf("mnt/%s: %v %v, want a directory %v", e, fi, err, mode)
		}
	}
	// What changes owner stops first, after the switch and before the
	// chown, with what depends on it, so nothing runs as the old owner on
	// files given away under it (MariaDB's shutdown could not delete its
	// tc.log, and refused the next start); the run step starts it again.
	// The entries here were made by the test's user, the owner 10001's.
	stopping, stop := strings.Index(out, "devopsy: stopping app (its data changes owner)\n"), strings.Index(docker, " stop app\n")
	if stopping < switched || stopping > giving || stop < 0 || stop > strings.Index(docker, "run --rm --name devopsy-owners-shop-prod-") {
		t.Errorf("a release whose entries change owner, stopping at %d, the stop at %d:\n%s\n%s", stopping, stop, out, docker)
	}
	me := strconv.Itoa(os.Getuid()) + ":" + strconv.Itoa(os.Getgid())
	// db's entry there already, as Docker makes a bind source; one missing
	// stops nothing, since no container mounts it.
	if err := os.MkdirAll(filepath.Join(s.mnt("prod"), "db"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, s.log+".shop-prod", "FAKE_APP_OWNER="+me+" FAKE_APP_MOUNT2=/cache FAKE_DB_OWNER=10001:10001\n", 0o644)
	out, code = s.run(nil, "@prod", "--release")
	if docker, _ := s.logs(); code != 0 || !strings.Contains(out, "devopsy: stopping db (its data changes owner) and app (depends on db)\n") || !strings.Contains(docker, " stop db app\n") {
		t.Errorf("a release whose db entry changes owner, its app depending on it (%d):\n%s\n%s", code, out, docker)
	}
	write(t, s.log+".shop-prod", "FAKE_APP_OWNER="+me+" FAKE_APP_MOUNT2=/cache FAKE_DB_OWNER="+me+"\n", 0o644)
	out, code = s.run(nil, "@prod", "--release")
	if docker, _ := s.logs(); code != 0 || strings.Contains(out, "stopping") || strings.Contains(docker, " stop ") || !strings.Contains(out, "devopsy: giving mnt/cache to "+me) {
		t.Errorf("a release whose entries are their owners' already stops something (%d):\n%s\n%s", code, out, docker)
	}
	write(t, s.log+".shop-prod", "FAKE_APP_OWNER=10001:10001 FAKE_APP_MOUNT2=/cache\n", 0o644)
	// Failing, it is a failed run step: nothing current on a first one.
	write(t, s.log+".shop-solo", "FAKE_APP_OWNER=10001:10001\n", 0o644)
	if out, code := s.run([]string{"FAIL_OWNERS=3"}, "@solo", "--release"); code == 0 || !strings.Contains(out, "giving the entries of mnt and the named volumes to their owners failed (1)") || strings.Contains(out, "deploy in shop-solo") || s.current("solo") != "" {
		t.Errorf("failing owners (%d), current %q:\n%s", code, s.current("solo"), out)
	}
	s.logs()

	// The child's owner, never the parent's: dev owns storage, prod's
	// labels say 10001:10001 too but count for nothing here.
	// Looked for as an owner, uid:gid: a release id at 22:00:00 has
	// 20000 in it.
	write(t, filepath.Join(s.mnt("prod"), "storage", "file.txt"), "from prod\n", 0o644)
	write(t, filepath.Join(s.mnt("prod"), "db", "ibdata"), "rows\n", 0o644)
	write(t, s.log+".shop-prod", "FAKE_APP_OWNER=20000:20000\n", 0o644)
	write(t, s.log+".shop-dev", "FAKE_APP_OWNER=10001:10001\n", 0o644)
	out, code = s.run(nil, "@dev", "--release")
	docker, _ = s.logs()
	if code != 0 || !strings.Contains(docker, "rsync -a --no-D --delete --numeric-ids --modify-window=-1 --sparse --chown=10001:10001 /src/storage/ /dst/storage/\n") || !strings.Contains(docker, "rsync -a --no-D --delete --numeric-ids --modify-window=-1 --sparse "+mapOf("dev")+" /src/db/ /dst/db/\n") || strings.Contains(docker, "20000:20000") {
		t.Errorf("a child's first release (%d):\n%s\n%s", code, out, docker)
	}

	// An mnt import on a target gives what it extracted to its owner,
	// before it counts as complete, in a container that mounts that
	// entry alone, labeled so that a leftover import's end removes it
	// (remote.TaskImport). Without a target, on macOS, it gives
	// nothing away (TestExportImport).
	_, errs, code := s.runIO(nil, tarOf(t, map[string]string{"storage/new.txt": "new\n"}), "@dev", "--import", "app", "--yes")
	docker, _ = s.logs()
	if code != 0 || !strings.Contains(errs, "devopsy: importing app: mnt/storage replaced\ndevopsy: giving mnt/storage to 10001:10001\n") || !regexp.MustCompile(`run --rm --name devopsy-import-shop-dev-[0-9]+-owners-0 --label devopsy.env=shop-dev --label devopsy.task=import --network none --mount type=bind,source=`+regexp.QuoteMeta(s.mnt("dev"))+`/storage,target=/mnt/storage devopsy.internal/util:5 sh -c set -eu`).MatchString(docker) {
		t.Errorf("an owned import on a target (%d):\n%s\n%s", code, errs, docker)
	}
	// Its owners' step failing keeps the mark, and --resolved, the way
	// out, gives the entry to its owner before it starts anything, as
	// the import would have (review of 2026-10-23, round 3: it started
	// the services on the entry as the tar's maker left it, 1000's from
	// a laptop or root's, which an app running as 10001, or MariaDB's
	// mode-600 files, cannot use until the next release).
	_, errs, code = s.runIO([]string{"FAIL_OWNERS=1"}, tarOf(t, map[string]string{"storage/new.txt": "new\n"}), "@dev", "--import", "app", "--yes")
	if docker, _ := s.logs(); code == 0 || !strings.Contains(docker, "-owners-0 --label devopsy.env=shop-dev --label devopsy.task=import --network none") || !strings.Contains(errs, "the import of app did not complete") {
		t.Fatalf("an import whose owners' step fails (%d):\n%s\n%s", code, errs, docker)
	}
	_, errs, code = s.runIO(nil, nil, "@dev", "--import", "app", "--resolved", "--yes")
	docker, _ = s.logs()
	owners, start := regexp.MustCompile(`run --rm --name devopsy-import-shop-dev-[0-9]+-owners-0 --label devopsy.env=shop-dev --label devopsy.task=import --network none --mount type=bind,source=`+regexp.QuoteMeta(s.mnt("dev"))+`/storage,target=/mnt/storage devopsy.internal/util:5 `).FindStringIndex(docker), strings.Index(docker, " start ")
	if code != 0 || owners == nil || start < owners[0] {
		t.Errorf("--resolved of an owned import (%d), its owners' step at %v, the start at %d:\n%s\n%s", code, owners, start, errs, docker)
	}

	// A rollback gives owners by the restored release's labels; labels
	// this devopsy cannot read there (here a value it does not know)
	// only warn, before the switch and after it, nothing
	// given away: a rollback never fails for them, as it never checks
	// roles or imports (review of 2026-10-23: it failed, and current
	// went back). Its run step's up reads no labels at all (review of
	// 2026-10-23, round 2: the local owners' step before up failed it on
	// them, and the restart after it too: labels are errors only where
	// they are read, never in Build).
	first := s.current("prod")
	s.releaseProd(nil)
	if s.current("prod") == first {
		t.Fatalf("second release did not go live")
	}
	// The util image the restored release's owners need, gone since (a
	// prune) and not buildable: the rollback fails before its switch,
	// nothing changed (review of 2026-10-23, round 2: it failed after
	// the switch, and went back).
	second := s.current("prod")
	out, code = s.run([]string{"FAKE_UTIL_MISSING=1", "FAIL_UTIL_BUILD=1"}, "@prod", "--rollback")
	if docker, _ := s.logs(); code == 0 || s.current("prod") != second || !strings.Contains(out, "building devopsy.internal/util:5") || !strings.Contains(out, "nothing changed: current is still") || strings.Contains(out, "current is now") || strings.Contains(docker, "devopsy-owners-") {
		t.Errorf("a rollback without the util image (%d), current %q, want %q:\n%s\n%s", code, s.current("prod"), second, out, docker)
	}
	// Two owners on one entry in the restored release: labels its
	// owners' step cannot read, so the check before the switch only
	// warns too.
	write(t, s.log+".shop-prod", "FAKE_APP_MOUNT=/db FAKE_APP_OWNER=1:1 FAKE_DB_OWNER=2:2\n", 0o644)
	out, code = s.run(nil, "@prod", "--rollback")
	if code != 0 || s.current("prod") != first || !strings.Contains(out, "devopsy: warning: the restored release's labels cannot be read: the entries of mnt and the named volumes will keep their owners\ndevopsy: | ./mnt/db is written by") {
		t.Errorf("a rollback to a release with two owners on an entry (%d), current %q, want %q:\n%s", code, s.current("prod"), first, out)
	}
	write(t, s.log+".shop-prod", "", 0o644)
	s.releaseProd(nil)
	s.logs()
	write(t, s.log+".shop-prod", "FAKE_APP=pause\n", 0o644)
	out, code = s.run(nil, "@prod", "--rollback")
	if code != 0 || s.current("prod") != first || !strings.Contains(out, "devopsy: warning: the restored release's labels cannot be read: the entries of mnt and the named volumes will keep their owners\ndevopsy: | service app: devopsy.data=pause: true or false") || !strings.Contains(out, "devopsy: warning: the entries of mnt and the named volumes keep their owners: the restored release's labels cannot be read\ndevopsy: | service app: devopsy.data=pause: true or false") || strings.Contains(out, "error") || strings.Contains(out, "the entries of mnt are left as they are") || !strings.Contains(out, "deploy in shop-prod") {
		t.Errorf("a rollback to a release with labels it cannot read (%d), current %q, want %q:\n%s", code, s.current("prod"), first, out)
	}
	if docker, _ := s.logs(); strings.Contains(docker, "devopsy-owners-") {
		t.Errorf("owners given away by labels that cannot be read:\n%s", docker)
	}
}

// The owners' step runs after the switch, so no signal stops it halfway
// (review of 2026-10-23, round 3): Go does not keep an inherited ignored
// SIGTERM, so the script's trap alone let a SIGTERM end it with entries
// left as they were, as it would have runImages.
func TestMntOwnersSignals(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	wait := filepath.Join(t.TempDir(), "owners")
	cmd := exec.Command(binary, cli.MntOwnersFlag)
	cmd.Dir = s.project
	cmd.Env = append(slices.Clone(s.env), "FAKE_APP_OWNER=10001:10001", "FAKE_APP_MOUNT2=/cache", "FAKE_OWNERS_WAIT="+wait)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitFile(t, wait, "the owners' step", startWait, out.String)
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGPIPE} {
		_ = cmd.Process.Signal(sig)
	}
	time.Sleep(200 * time.Millisecond)
	write(t, wait+".go", "", 0o644)
	err := cmd.Wait()
	if docker, _ := s.logs(); err != nil || strings.Count(docker, "run --rm --name devopsy-owners-") != 2 {
		t.Errorf("signalled during its first entry: %v\n%s\n%s", err, out.String(), docker)
	}
}

// The mounts check refuses before the switch: nothing goes live, nothing
// runs (the refusals themselves: internal/cli's TestCheckMounts). It
// runs after the prepare steps, which may make the secrets compose
// requires (review of 2026-10-23: before them, compose config failed on
// a first release and the check passed it unchecked). With an entry
// owned, it refuses one that is a symbolic link in shared/mnt, and
// readies the util image the owners' step needs after the switch.
func TestCheckMountsRelease(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	out, code := s.run([]string{"FAKE_APP_MOUNT=/../cache"}, "@prod", "--release")
	if code == 0 || s.current("prod") != "" || strings.Contains(out, "deploy in") || !strings.Contains(out, "devopsy: error: the mounts check refuses the release: it does not go live") || !strings.Contains(out, "app mounts ./.devopsy/cache writable: it is in the release, and the next one replaces it") || !strings.Contains(out, "not made current") {
		t.Errorf("a writable mount in the release (%d), current %q:\n%s", code, s.current("prod"), out)
	}

	// A prepare step makes the secret compose requires (drupal11's and
	// the registry's ${DB_PASSWORD:?}): the check still sees the mount.
	config := filepath.Join(s.dot, "config.yaml")
	write(t, config, readString(config)+"  secret: {release: {prepare: [secrets], run: deploy}}\n", 0o644)
	write(t, filepath.Join(s.dot, "commands", "secrets"), "#!/bin/sh\n## Description: generates the secrets\ngrep -q '^SECRET=' \"$DEVOPSY_PROJECT_DIR/.env\" 2>/dev/null || echo SECRET=generated >> \"$DEVOPSY_PROJECT_DIR/.env\"\n", 0o755)
	// compose config fails while SECRET is unset, as for ${SECRET:?}.
	write(t, s.log+".shop-secret", "FAKE_APP_MOUNT=/../cache\ncase \"$*\" in *\" config --format json\") [ -n \"${SECRET:-}\" ] || { echo 'required variable SECRET is missing a value' >&2; exit 1; } ;; esac\n", 0o644)
	out, code = s.run(nil, "@secret", "--release")
	if code == 0 || s.current("secret") != "" || !strings.Contains(out, "app mounts ./.devopsy/cache writable") {
		t.Errorf("a first release whose prepare makes its secrets (%d), current %q:\n%s", code, s.current("secret"), out)
	}

	// An owned entry that is a symbolic link: Docker would mount what it
	// points to.
	write(t, s.log+".shop-solo", "FAKE_APP_OWNER=10001:10001\n", 0o644)
	if err := os.MkdirAll(s.mnt("solo"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(s.mnt("solo"), "storage")); err != nil {
		t.Fatal(err)
	}
	out, code = s.run(nil, "@solo", "--release")
	if code == 0 || s.current("solo") != "" || !strings.Contains(out, "devopsy: | mnt/storage is a symbolic link") || !strings.Contains(out, "make each a directory of its own in shared/mnt") {
		t.Errorf("an owned entry a link (%d), current %q:\n%s", code, s.current("solo"), out)
	}
	s.logs()

	// The util image missing and its build failing (a registry down):
	// refused before the switch, not failed after it.
	write(t, s.log+".shop-slow", "FAKE_APP_OWNER=10001:10001\n", 0o644)
	out, code = s.run([]string{"FAKE_UTIL_MISSING=1", "FAIL_UTIL_BUILD=1"}, "@slow", "--release")
	docker, _ := s.logs()
	if code == 0 || s.current("slow") != "" || !strings.Contains(out, "building devopsy.internal/util:5") || !strings.Contains(out, "not made current") || strings.Contains(docker, "devopsy-owners-") {
		t.Errorf("no util image (%d), current %q:\n%s\n%s", code, s.current("slow"), out, docker)
	}

	// What the owners' step refuses after the switch, the check refuses
	// before it (or neither does): here a value it does not know,
	// which the check once parsed past. Review of 2026-10-23 (round 2):
	// the check passed, the release went live and failed in
	// --mnt-owners, for a project with no owner at all (on main, a
	// release that does not sync never read it).
	write(t, s.log+".shop-prod", "FAKE_APP=pause\n", 0o644)
	out, code = s.run(nil, "@prod", "--release")
	write(t, s.log+".shop-prod", "", 0o644)
	if code == 0 || strings.Contains(out, "current is now") || !strings.Contains(out, "devopsy: error: the mounts check refuses the release, whose labels cannot be read: it does not go live\ndevopsy: | service app: devopsy.data=pause: true or false") {
		t.Errorf("refused after the switch, not before (%d), current %q:\n%s", code, s.current("prod"), out)
	}

	// Two data services without their version: each said whole, with its
	// details, the second too (review: flattened into one detail line,
	// only the first service's message reached the release).
	write(t, s.log+".shop-prod", "FAKE_APP=true\nFAKE_DB=true\n", 0o644)
	out, code = s.run(nil, "@prod", "--release")
	write(t, s.log+".shop-prod", "", 0o644)
	for _, svc := range []string{"app", "db"} {
		if code == 0 || strings.Contains(out, "current is now") || !strings.Contains(out, "devopsy: error: "+svc+": devopsy.data.version is missing\ndevopsy: | a new image can upgrade its data in place") || !strings.Contains(out, "devopsy: | set one of these labels on "+svc+":") {
			t.Errorf("%s without its version (%d):\n%s", svc, code, out)
		}
	}
}

// A reset gives the owned entries back to their owners once mnt is
// emptied: the services it then creates, and a stream's import, would
// otherwise find root's entries Docker made.
func TestMntOwnersReset(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	s.logs()
	write(t, s.log+".shop-dev", "FAKE_APP_OWNER=10001:10001 FAKE_DB_VOLUME=dbdata FAKE_VOLUME_NOCOPY=1 FAKE_DB_OWNER=2000000123:2000000123\n", 0o644)
	out, code := s.run(nil, "@dev", "--reset", "--yes")
	docker, _ := s.logs()
	// The owned volume's root too, once the wipe made it again.
	if vol := regexp.MustCompile(`-owners-vol-0 --label devopsy\.env=shop-dev --label devopsy\.task=sync-[0-9.a-f]+ --network none -v shop-dev_dbdata:/vol/dbdata .* sh dbdata 2000000123:2000000123\n`).FindStringIndex(docker); code != 0 || vol == nil || vol[0] < strings.Index(docker, "-wipe ") {
		t.Errorf("reset, an owned volume (%d):\n%s\n%s", code, out, docker)
	}
	// Both the sync's own (remote.SyncTask), which its holder ends.
	wipe := regexp.MustCompile(`-wipe --label devopsy\.env=shop-dev --label devopsy\.task=sync-[0-9.a-f]+ -v `).FindStringIndex(docker)
	owners := regexp.MustCompile(`-owners-1 --label devopsy\.env=shop-dev --label devopsy\.task=sync-[0-9.a-f]+ --network none --mount type=bind,source=` + regexp.QuoteMeta(s.mnt("dev")) + `/storage,target=/mnt/storage `).FindStringIndex(docker)
	if code != 0 || wipe == nil || owners == nil || owners[0] < wipe[0] || !strings.Contains(docker, "run --rm --name devopsy-sync-") {
		t.Errorf("reset (%d):\n%s\n%s", code, out, docker)
	}
}

// devopsy.mnt.owner owns the named volumes its service mounts writable: the
// owners' step right after the switch makes a missing one and gives its
// root, its root alone, to the owner, in a util container mounting it
// alone at a path the image lacks, and does it again at every release
// (it heals a volume Docker made first). A mount of it without nocopy, by
// any service, refuses the release before the switch: Docker would fill
// it from the image and give its root the image's owner. A chown the
// volume's driver refuses fails the step with words. Without a target,
// before a start, the same on macOS as on Linux, and a mount without nocopy
// refuses the start.
func TestMntOwnersVolume(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	vol := []string{"FAKE_DB_VOLUME=dbdata", "FAKE_DB_NO_BIND=1", "FAKE_DB_OWNER=2000000123:2000000123"}
	nocopy := append(slices.Clone(vol), "FAKE_VOLUME_NOCOPY=1")
	out, code := s.run(vol, "@solo", "--release")
	if code == 0 || s.current("solo") != "" || !strings.Contains(out, "devopsy: error: the mounts check refuses the release: it does not go live") ||
		!strings.Contains(out, "devopsy: | db mounts the volume dbdata at /data without nocopy, and db owns it (devopsy.mnt.owner=2000000123:2000000123): Docker would fill it from the image at its first mount, its root then the image's") ||
		!strings.Contains(out, "mount it with nocopy in every service") {
		t.Errorf("an owned volume mounted without nocopy (%d), current %q:\n%s", code, s.current("solo"), out)
	}
	s.logs()
	own := "-vol-0 --label devopsy.env=shop-solo --label devopsy.task=owners --network none -v shop-solo_dbdata:/vol/dbdata devopsy.internal/util:5 sh -c chown \"$2\" \"/vol/$1\" sh dbdata 2000000123:2000000123\n"
	for _, again := range []bool{false, true} {
		out, code = s.run(nocopy, "@solo", "--release")
		docker, _ := s.logs()
		switched, giving, deployed := strings.Index(out, "current is now"), strings.Index(out, "devopsy: giving the volume dbdata's root to 2000000123:2000000123"), strings.Index(out, "deploy in shop-solo")
		create := strings.Index(docker, "volume create --label com.docker.compose.project=shop-solo --label com.docker.compose.volume=dbdata shop-solo_dbdata\n")
		if code != 0 || switched < 0 || giving < switched || deployed < giving || !strings.Contains(docker, own) || (create < 0) == !again || create > strings.Index(docker, own) {
			t.Errorf("an owned volume's root, again %v (%d):\n%s\n%s", again, code, out, docker)
		}
	}
	// A root another owner has stops what mounts it first, with its
	// dependents, before the chown; one that is its owner's stops nothing
	// (above).
	out, code = s.run(append(slices.Clone(nocopy), "FAKE_VOLUME_ROOTS=dbdata 1:1"), "@solo", "--release")
	if docker, _ := s.logs(); code != 0 || !strings.Contains(out, "devopsy: stopping db (its data changes owner) and app (depends on db)\n") || strings.Index(docker, " stop db app\n") > strings.Index(docker, own) ||
		!strings.Contains(docker, "-roots --label devopsy.env=shop-solo --label devopsy.task=owners --network none -v shop-solo_dbdata:/vol/dbdata:ro devopsy.internal/util:5 sh -c ") {
		t.Errorf("an owned volume whose root changes owner (%d):\n%s\n%s", code, out, docker)
	}
	// A driver refusing the chown (a share): the step fails, a failed run step.
	out, code = s.run(append(slices.Clone(nocopy), "FAIL_OWNERS=1"), "@solo", "--release")
	if code == 0 || !strings.Contains(out, "devopsy: error: giving the volume dbdata's root to 2000000123:2000000123 (devopsy.mnt.owner): exit status 1") || !strings.Contains(out, "a share's may refuse one") || !strings.Contains(out, "owners failed (1), current is back to") {
		t.Errorf("a chown the driver refuses (%d):\n%s", code, out)
	}
	s.logs()

	// Without a target, on macOS as on Linux: made and its root given before
	// compose starts.
	compose := filepath.Join(s.dot, "compose.yaml")
	out, code = s.run(nocopy, "up", "-d")
	docker, _ := s.logs()
	if code != 0 || !regexp.MustCompile(`run --rm --name devopsy-owners-shop-[0-9]+-vol-0 .* -v shop_dbdata:/vol/dbdata devopsy.internal/util:5 sh -c chown "\$2" "/vol/\$1" sh dbdata 2000000123:2000000123\n`).MatchString(docker) ||
		!strings.Contains(docker, "volume create --label com.docker.compose.project=shop --label com.docker.compose.volume=dbdata shop_dbdata\n") || strings.Index(docker, "-vol-0 ") > strings.Index(docker, "compose -f "+compose+" up -d") {
		t.Errorf("a local up with an owned volume (%d):\n%s\n%s", code, out, docker)
	}
	out, code = s.run(vol, "up", "-d")
	if docker, _ := s.logs(); code == 0 || !strings.Contains(out, "devopsy: error: a named volume devopsy.mnt.owner owns is refused\ndevopsy: | db mounts the volume dbdata at /data without nocopy") || strings.Contains(docker, " up -d") {
		t.Errorf("a local up with an owned volume without nocopy (%d):\n%s\n%s", code, out, docker)
	}
}

// An owner from an inherited variable follows the parent's in the same
// release that syncs: the owners' step, right after the switch and
// before the sync, reads the labels with the sync's pending inherit file
// (remote.InheritPendingEnv), as the sync's own rsync --chown does, so
// an owned entry the sync does not copy gets the new owner too (review
// of 2026-10-23, round 4, asked whether it read the old inherit.env).
func TestMntOwnersInherited(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, filepath.Join(s.dot, "config.yaml"), "project: shop\ndefaults:\n  mode: image\n  release: deploy\nenvironments:\n  prod: {inherit: [FAKE_APP_OWNER]}\n  dev: {parent: prod}\n", 0o644)
	prodEnv := filepath.Join(s.root, "shop", "prod", "shared", ".env")
	write(t, prodEnv, "FAKE_APP_OWNER=10001:10001\n", 0o600)
	s.releaseProd([]string{"FAKE_APP_MOUNT2=/cache"})
	if out, code := s.run([]string{"FAKE_APP_MOUNT2=/cache"}, "@dev", "--release"); code != 0 || !strings.Contains(out, "devopsy: giving mnt/cache to 10001:10001\ndevopsy: giving mnt/storage to 10001:10001") {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	s.logs()
	write(t, prodEnv, "FAKE_APP_OWNER=20002:20002\n", 0o600)
	out, code := s.run([]string{"FAKE_APP_MOUNT2=/cache"}, "@dev", "--release-sync", "--yes")
	docker, _ := s.logs()
	if code != 0 || !strings.Contains(out, "devopsy: giving mnt/cache to 20002:20002\ndevopsy: giving mnt/storage to 20002:20002") || !strings.Contains(docker, "chown_entry \"$1\" \"$2\"\n sh cache 20002:20002\n") || !strings.Contains(docker, "--chown=20002:20002 /src/storage/ /dst/storage/") || strings.Contains(docker, "10001:10001") {
		t.Errorf("a release that syncs, its owner inherited (%d):\n%s\n%s", code, out, docker)
	}
	if got := readString(filepath.Join(s.root, "shop", "dev", "shared", "inherit.env")); got != "FAKE_APP_OWNER='20002:20002'\n" {
		t.Errorf("inherit.env: %q", got)
	}
}

// Without a target, before compose starts anything, an owned entry missing is
// made, and on Linux an entry not its
// owner's is given away in a util container, only then; on macOS (Docker Desktop, OrbStack) ownership is
// never checked. A command that starts nothing reads no labels.
func TestMntOwnersLocal(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	compose := filepath.Join(s.dot, "compose.yaml")
	owned := []string{"FAKE_APP_OWNER=10001:10001"}
	if out, code := s.run(owned, "ps"); code != 0 {
		t.Fatalf("ps (%d):\n%s", code, out)
	}
	if docker, _ := s.logs(); strings.Contains(docker, "config --format json") || fileExists(filepath.Join(s.dot, "mnt", "storage")) {
		t.Errorf("labels read for ps:\n%s", docker)
	}
	// Labels devopsy cannot read (a value it does not know) are a
	// warning, and compose's command goes on: it says what is wrong with
	// its own files (review of 2026-10-23, round 2: up failed on them).
	out, code := s.run(append(slices.Clone(owned), "FAKE_APP=pause"), "up", "-d")
	if docker, _ := s.logs(); code != 0 || !strings.Contains(out, "devopsy: warning: the entries of mnt and the named volumes are left as they are: the labels cannot be read\ndevopsy: | service app: devopsy.data=pause: true or false") || !strings.Contains(docker, "compose -f "+compose+" up -d") {
		t.Errorf("up on labels that cannot be read (%d):\n%s\n%s", code, out, docker)
	}
	// compose's watch starts the services first too (unless --no-up),
	// and scale creates containers (review of 2026-10-23, round 2: both
	// left the entries for Docker to make root's).
	// Another terminal's owners' step of this very project may run: never
	// removed (no lock holds it off), only one under this devopsy's own
	// container's name.
	left := append(slices.Clone(owned), "FAKE_LEFT=devopsy-owners-shop-99-0:shop:owners")
	for _, args := range [][]string{{"watch"}, {"scale", "app=2"}, {"up", "-d"}, {"--profile", "web", "run", "--rm", "app"}} {
		os.RemoveAll(filepath.Join(s.dot, "mnt"))
		out, code := s.run(left, args...)
		docker, _ := s.logs()
		container := strings.Contains(docker, "run --rm --name devopsy-owners-")
		if code != 0 || !fileExists(filepath.Join(s.dot, "mnt", "storage")) || container != (runtime.GOOS != "darwin") || !strings.Contains(docker, "compose -f "+compose) {
			t.Errorf("%v (%d), the util container %v:\n%s\n%s", args, code, container, out, docker)
		}
		if strings.Contains(docker, "rm -f devopsy-owners-shop-99-0") {
			t.Errorf("%v removed another terminal's owners' container:\n%s", args, docker)
		}
	}
	// An owned entry that is a symbolic link (an entry shared between
	// worktrees, a database on another disk) is a warning naming it, left
	// as it is, and the command goes on: Docker mounts what it points to,
	// the developer's choice in the local environment (review of
	// 2026-10-23, round 3: makeEntry refused it and every up failed
	// before compose; on a server the mounts check refuses one before the
	// switch).
	os.RemoveAll(filepath.Join(s.dot, "mnt"))
	elsewhere := filepath.Join(t.TempDir(), "storage")
	if err := os.MkdirAll(elsewhere, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(s.dot, "mnt"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, filepath.Join(s.dot, "mnt", "storage")); err != nil {
		t.Fatal(err)
	}
	out, code = s.run(owned, "up", "-d")
	if docker, _ := s.logs(); code != 0 || !strings.Contains(out, "devopsy: warning: mnt/storage is a symbolic link: devopsy leaves it and what it points to as they are") || strings.Contains(docker, "devopsy-owners-") || !strings.Contains(docker, "compose -f "+compose+" up -d") {
		t.Errorf("up with a linked owned entry (%d):\n%s\n%s", code, out, docker)
	}
	os.Remove(filepath.Join(s.dot, "mnt", "storage"))
	if err := os.Mkdir(filepath.Join(s.dot, "mnt", "storage"), 0o755); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "darwin" {
		return
	}
	// The entry there and another's (the test's user, the label 10001):
	// the running app stops before it is given away, as in a release.
	out, code = s.run(owned, "up", "-d")
	if docker, _ := s.logs(); code != 0 || !strings.Contains(out, "devopsy: stopping app (its data changes owner)\n") || strings.Index(docker, " stop app\n") > strings.Index(docker, "run --rm --name devopsy-owners-") {
		t.Errorf("a local up whose entry changes owner (%d):\n%s\n%s", code, out, docker)
	}
	// The entry there and its owner's (the test's own user): nothing to do.
	uid, gid := os.Getuid(), os.Getgid()
	if out, code := s.run([]string{"FAKE_APP_OWNER=" + strconv.Itoa(uid) + ":" + strconv.Itoa(gid)}, "start"); code != 0 {
		t.Fatalf("start (%d):\n%s", code, out)
	}
	if docker, _ := s.logs(); strings.Contains(docker, "devopsy-owners-") {
		t.Errorf("an entry its owner's given away again:\n%s", docker)
	}
}

// The util container's scripts parse (sh -n, as the servers' scripts
// do in internal/remote), and the scan (chownEntry, a release's and an
// import's) survives a file a running service removes meanwhile: its
// chown fails, find with it, and only what is left with another owner
// fails the scan (review of 2026-10-23: the release failed after its
// switch and went back), or a look again that fails itself, a directory
// find cannot read (review of 2026-10-23, round 2: it passed, 2>/dev/null
// || true). The fake find takes every file for another owner's, as a
// scan of an entry another machine wrote would, then asks the real one
// what is left (GNU's -ignore_readdir_race left out: macOS's has none),
// or, with FOREIGN=<name>, takes the files of that name for another's
// in that look too; with OWNED, an entry all its owner's, the first look
// finds nothing, and nothing is said or given.
// A FIFO in the entry is never given away nor counted as left with
// another owner (review of 2026-10-23, round 4: the scan gave every kind
// of file away, a device node to the entry's owner included).
func TestMntScripts(t *testing.T) {
	t.Parallel()
	for name, script := range map[string]string{"ownEntry": ownEntry, "emptyAndExtract": emptyAndExtract} {
		if out, err := exec.Command("sh", "-n", "-c", script).CombinedOutput(); err != nil {
			t.Errorf("%s: %v\n%s", name, err, out)
		}
	}
	tmp := t.TempDir()
	mnt, bin, looked := filepath.Join(tmp, "mnt"), filepath.Join(tmp, "bin"), filepath.Join(tmp, "looked")
	write(t, filepath.Join(bin, "find"), `#!/bin/sh
p=$1; shift
# The first look of a run (ownEntry's) and the chown's take every file
# for another's; the look for what is left asks the real one.
case " $* " in *" -exec "*) foreign=1 ;; *) foreign=${FOREIGN:-} ;; esac
[ -n "${OWNED:-}" ] || [ -e '`+looked+`' ] || { : >'`+looked+`'; foreign=1; }
[ -z "$foreign" ] || [ "$foreign" = 1 ] || set -- -name "$foreign" "$@"
u=
for a; do
  shift
  [ "$a" = -ignore_readdir_race ] && continue
  [ -n "$u" ] && a=2147483646 u=
  [ "$a" = -user ] && u=$foreign
  set -- "$@" "$a"
done
case " $* " in *" -exec "*) exec /usr/bin/find "$p" "$@" ;; esac
[ -z "${FIND_FAIL:-}" ] || { echo "find: '$p/private': Permission denied" >&2; exit 1; }
exec /usr/bin/find "$p" "$@"
`, 0o755)
	// The app removes tmp-123 between find's look and the chown.
	write(t, filepath.Join(bin, "chown"), `#!/bin/sh
shift 2
for f; do
  case $f in *tmp-*) rm -f "$f"; echo "chown: cannot access '$f': No such file or directory" >&2; st=1 ;; *) echo "$f" >> "$CHOWNED" ;; esac
done
exit ${st:-0}
`, 0o755)
	script := strings.ReplaceAll(ownEntry, `"/mnt/`, `"`+mnt+`/`)
	own := strconv.Itoa(os.Getuid()) + ":" + strconv.Itoa(os.Getgid())
	for _, c := range []struct {
		owner, findFail string
		fails           bool
	}{{own, "", false}, {"99999:99999", "", true}, {own, "1", true}} {
		write(t, filepath.Join(mnt, "storage", "keep.txt"), "x\n", 0o644)
		write(t, filepath.Join(mnt, "storage", "tmp-123"), "x\n", 0o644)
		chowned := filepath.Join(tmp, "chowned")
		os.Remove(chowned)
		os.Remove(looked)
		cmd := exec.Command("sh", "-c", script, "sh", "storage", c.owner)
		cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "CHOWNED=" + chowned, "FIND_FAIL=" + c.findFail}
		out, err := cmd.CombinedOutput()
		if (err != nil) != c.fails || strings.Contains(string(out), "cannot access") == !c.fails {
			t.Errorf("owner %s, find failing %q, a file the app removed during the scan: %v (fails: %v)\n%s", c.owner, c.findFail, err, c.fails, out)
		}
		if c.findFail != "" && !strings.Contains(string(out), "Permission denied") {
			t.Errorf("find's own failure not said:\n%s", out)
		}
		if got := readString(chowned); !strings.Contains(got, "keep.txt") {
			t.Errorf("the rest not given away: %q", got)
		}
	}

	// An entry all its owner's already: nothing printed, so nothing said, and no chown.
	chowned := filepath.Join(tmp, "chowned")
	os.Remove(chowned)
	cmd := exec.Command("sh", "-c", script, "sh", "storage", own)
	cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "CHOWNED=" + chowned, "OWNED=1"}
	if out, err := cmd.CombinedOutput(); err != nil || len(out) != 0 || fileExists(chowned) {
		t.Errorf("an entry its owner's already: %v, chowned %v:\n%s", err, fileExists(chowned), out)
	}

	// A FIFO (as a device node, which only root can make) keeps its
	// owner, and is not left with another either.
	os.RemoveAll(filepath.Join(mnt, "storage"))
	write(t, filepath.Join(mnt, "storage", "tmp-123"), "x\n", 0o644)
	if err := syscall.Mkfifo(filepath.Join(mnt, "storage", "fifo"), 0o644); err != nil {
		t.Fatal(err)
	}
	os.Remove(chowned)
	os.Remove(looked)
	cmd = exec.Command("sh", "-c", script, "sh", "storage", own)
	cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "CHOWNED=" + chowned, "FOREIGN=fifo"}
	if out, err := cmd.CombinedOutput(); err != nil || strings.Contains(readString(chowned), "fifo") {
		t.Errorf("a FIFO in the entry: %v, given away: %q\n%s", err, readString(chowned), out)
	}

	// A tree of many directories, all of another owner (data from before
	// the label, an import of a tar made elsewhere) is given away in a few
	// chowns, as find -exec ... + batches them, not one per directory.
	// Review of 2026-10-23 (round 2): -execdir runs chown once per
	// directory; measured in devopsy.internal/util:5 on a Docker volume, 20,200
	// directories of 40,201 inodes took 22.7 s against 0.43 s for -exec
	// +, after the switch (a release) or with the services stopped (an
	// import), so a Drupal files tree took minutes.
	os.RemoveAll(filepath.Join(mnt, "storage"))
	for i := range 200 {
		write(t, filepath.Join(mnt, "storage", "d"+strconv.Itoa(i), "f"), "x\n", 0o644)
	}
	calls := filepath.Join(tmp, "calls")
	os.Remove(looked)
	write(t, filepath.Join(bin, "chown"), "#!/bin/sh\necho >> \"$CALLS\"\n", 0o755)
	cmd = exec.Command("sh", "-c", script, "sh", "storage", own)
	cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "CALLS=" + calls}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("a tree of many directories: %v\n%s", err, out)
	}
	if n := strings.Count(readString(calls), "\n"); n == 0 || n > 10 {
		t.Errorf("a tree of 200 directories given away in %d chowns", n)
	}
}

// The owners' container's mount: its source one CSV field, as Docker
// parses --mount, so an entry's name with a comma stays one path; the
// entry made first when missing, and refused when it is a symbolic link
// (Docker would mount what it points to).
func TestOwnersMount(t *testing.T) {
	t.Parallel()
	if got, err := bindMount("/srv/mnt/a,b", "/mnt/a,b"); err != nil || got != `type=bind,"source=/srv/mnt/a,b","target=/mnt/a,b"` {
		t.Errorf("bindMount: %q %v", got, err)
	}
	mnt := filepath.Join(t.TempDir(), "mnt")
	if err := makeEntry(mnt, "storage"); err != nil || !fileExists(filepath.Join(mnt, "storage")) {
		t.Errorf("a missing entry: %v", err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(mnt, "link")); err != nil {
		t.Fatal(err)
	}
	if err := makeEntry(mnt, "link"); err == nil || !strings.Contains(err.Error(), "mnt/link is a symbolic link") {
		t.Errorf("an entry a link: %v", err)
	}
}

// An import gives its owned volumes' roots to their owners after its extraction, as its
// entries': a tar carries its maker's owners, the root's included.
func TestImportGivesAnOwnedVolumesRoot(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	env := []string{"FAKE_DB_VOLUME=dbdata", "FAKE_DB_NO_BIND=1", "FAKE_DB_OWNER=2000000123:2000000123", "FAKE_VOLUME_NOCOPY=1"}
	if out, code := s.run(env, "@solo", "--release"); code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	s.logs()
	_, errs, code := s.runIO(env, tarOf(t, map[string]string{"dbdata/ibd": "pages\n"}), "@solo", "--import", "db", "--yes")
	docker, _ := s.logs()
	if code != 0 {
		t.Fatalf("the import (%d):\n%s\n%s", code, errs, docker)
	}
	extract := strings.Index(docker, "--mount type=volume,source=shop-solo_dbdata,target=/mnt/dbdata")
	own := regexp.MustCompile(`-v shop-solo_dbdata:/vol/dbdata devopsy\.internal/util:5 sh -c chown "\$2" "/vol/\$1" sh dbdata 2000000123:2000000123\n`).FindStringIndex(docker)
	if extract < 0 || own == nil || own[0] < extract {
		t.Errorf("the owned volume's root not given after the import's extraction (extract at %d, owner at %v):\n%s\n%s", extract, own, errs, docker)
	}
}
