package main

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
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
	"github.com/hanoii/devopsy-cli/internal/images"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// importHook is a data capability's import for the fake project: it
// records its pid and its parent's (the server's devopsy), which of the
// release's lock descriptors it got, waits for $FAKE_HOOK_WAIT.go when
// told, then takes stdin, failing with FAKE_FAIL_IMPORT.
var importHook = `#!/bin/sh
` + testfile.Waits + `# A sync's import on the same server gets none of these: a clean
# environment.
echo $$ >"${FAKE_HOOK_PID:-/dev/null}"
echo $PPID >"${FAKE_HOOK_PPID:-/dev/null}"
for fd in 8 9; do [ ! -e /dev/fd/$fd ] || [ -z "${FAKE_HOOK_PID:-}" ] || echo "$fd" >>"$FAKE_HOOK_PID.fds"; done
if [ -n "${FAKE_HOOK_WAIT:-}" ]; then : >"$FAKE_HOOK_WAIT"; waitFor "$FAKE_HOOK_WAIT.go"; fi
{ echo "import $1 into $COMPOSE_PROJECT_NAME"; cat; } >"${FAKE_IMPORTED:-/dev/null}"
[ -z "${FAKE_FAIL_IMPORT:-}" ] || exit 4
`

// importSetup is a released prod (no parent) whose db is a stream (never
// stopped: its import needs it running), app labeled import and worker,
// depending on db, without a stop label: an import of db stops app and
// keeps worker running, named.
type importSetup struct {
	*syncSetup
	tmp, base, imported string
	env                 []string
}

func newImportSetup(t *testing.T) *importSetup {
	s := newSyncSetup(t)
	caps := filepath.Join(s.dot, "capabilities", "data")
	write(t, filepath.Join(caps, "export"), "#!/bin/sh\necho dump of $1\n", 0o755)
	write(t, filepath.Join(caps, "import"), importHook, 0o755)
	s.releaseProd(nil)
	write(t, s.log+".shop-prod", "FAKE_DB=stream\nFAKE_APP=mnt+import\nFAKE_WORKER=none\n", 0o644)
	tmp := t.TempDir()
	is := &importSetup{syncSetup: s, tmp: tmp, base: filepath.Join(s.root, "shop", "prod"), imported: filepath.Join(tmp, "imported")}
	is.env = []string{"FAKE_IMPORTED=" + is.imported, "FAKE_HOOK_PID=" + filepath.Join(tmp, "hook.pid"), "FAKE_HOOK_PPID=" + filepath.Join(tmp, "hook.ppid")}
	return is
}

func (s *importSetup) mark() *remote.Incomplete { return readMark(s.base) }

// wait waits for cmd, up to 20 seconds, then kills it and fails.
func (s *importSetup) wait(cmd *exec.Cmd, errs *bytes.Buffer, what string) error {
	s.t.Helper()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return err
	case <-time.After(20 * time.Second):
		_ = cmd.Process.Kill()
		<-done
		s.t.Fatalf("%s never ended:\n%s", what, errs)
		return nil
	}
}

func (s *importSetup) record() string { return readString(filepath.Join(s.base, syncState)) }

// stopped is what the fake docker has stopped in prod.
func (s *importSetup) stopped() []string {
	return strings.Fields(readString(s.log + ".stopped.shop-prod"))
}

// start is the sync setup's start with the import's variables.
func (s *importSetup) start(extra []string, stdin []byte, args ...string) (*exec.Cmd, *bytes.Buffer) {
	s.t.Helper()
	return s.syncSetup.start(append(slices.Clone(s.env), extra...), stdin, args...)
}

// An import on a target, from its first write: the mark and the record
// exist while it loads; one that fails keeps what it stopped down, the
// imported service and what depends on it too, recorded, with the ways
// out and never --sync (prod has no parent); nothing runs on the data
// (a release refused before its upload, an export warns, another
// service's import refused before stdin is read) until an import of
// that service completes, which starts what the record holds and only
// then removes both.
func TestImportMarkOnTarget(t *testing.T) {
	t.Parallel()
	s := newImportSetup(t)
	os.Remove(s.log + ".locked")
	wait := filepath.Join(s.tmp, "hook")
	cmd, errs := s.start([]string{"FAKE_HOOK_WAIT=" + wait}, []byte("rows\n"), "@prod", "--import", "db", "--yes")
	waitFile(t, wait, "the import's hook", startWait, errs.String)
	if m := s.mark(); !m.IsImport() || m.From != "db" || !strings.Contains(s.record(), "stop app ") || !strings.Contains(s.record(), "writer ") {
		t.Errorf("while it loads: mark %+v, record %q", m, s.record())
	}
	// The hook holds none of the release's locks.
	if fds := readString(filepath.Join(s.tmp, "hook.pid.fds")); fds != "" {
		t.Errorf("the hook got the release lock's descriptors: %q", fds)
	}
	write(t, wait+".go", "", 0o644)
	if err := s.wait(cmd, errs, "the import"); err != nil || readString(s.imported) != "import db into shop-prod\nrows\n" {
		t.Fatalf("a complete import (%v):\n%s", err, errs)
	}
	if s.mark() != nil || fileExists(filepath.Join(s.base, syncState)) || slices.Contains(s.stopped(), "app") {
		t.Errorf("after a complete import: mark %+v, record %q, stopped %v", s.mark(), s.record(), s.stopped())
	}
	// Its compose calls do hold the release lock, unlike its writer: a
	// stop or a start a devopsy killed outright left running would race
	// the next lock-taker's (Docker finishes a stop its client left), so
	// that one must wait for it, as it waits for any other script's.
	if locked := readString(s.log + ".locked"); !strings.Contains(locked, "shop-prod compose stop app") || !strings.Contains(locked, "shop-prod compose start app") {
		t.Errorf("the import's stop and start without the release lock:\n%s", locked)
	}
	if !strings.Contains(errs.String(), "devopsy: stopping app (import)\n") || !strings.Contains(errs.String(), "worker depends on db and keeps running while it is imported") || strings.Contains(errs.String(), remote.ImportMarker) {
		t.Errorf("a complete import said:\n%s", errs)
	}
	s.logs()

	// A failure from the first write: app (stopped for it), db (imported)
	// and worker (depending on it) stay down, recorded.
	_, out, code := s.runIO(append(s.env, "FAKE_FAIL_IMPORT=1"), []byte("rows\n"), "@prod", "--import", "db", "--yes")
	docker, _ := s.logs()
	if m := s.mark(); code == 0 || !m.IsImport() || m.From != "db" || !strings.Contains(out, "the import of db did not complete: db's data may be partial\ndevopsy: | app, db and worker stay down\n") {
		t.Fatalf("a failing import (%d), mark %+v:\n%s", code, m, out)
	}
	// Each stop line names the import's own record, its stopper.
	if rec := s.record(); !regexp.MustCompile(`^stop app import\.[0-9]+\nstop db import\.[0-9]+\nstop worker import\.[0-9]+\n$`).MatchString(rec) {
		t.Errorf("the record: %q", rec)
	}
	if !strings.Contains(docker, " stop db worker\n") || strings.Contains(docker, " start ") {
		t.Errorf("a failing import, docker:\n%s", docker)
	}
	if log := readString(filepath.Join(s.base, syncLog)); !strings.Contains(log, "from here the import of db goes on whatever happens to the session") {
		t.Errorf("the server's log of the import: %q", log)
	}

	// Nothing runs on it, said with the import's ways out.
	fixes := []string{"import it again, a complete file on its stdin:\n", "devopsy @prod --import db\n", "devopsy @prod --import db --resolved"}
	if out, code := s.run(nil, "@prod", "--status"); code != statusWarned || !strings.Contains(out, "the import of db did not complete") || strings.Contains(out, "--sync") {
		t.Errorf("--status (%d):\n%s", code, out)
	} else {
		for _, f := range fixes {
			if !strings.Contains(out, f) {
				t.Errorf("--status misses %q:\n%s", f, out)
			}
		}
	}
	releases, _ := os.ReadDir(filepath.Join(s.base, "releases"))
	if out, code := s.run(nil, "@prod", "--release"); code == 0 || !strings.Contains(out, "the import of db into @prod did not complete") || strings.Contains(out, "--sync") || !strings.Contains(out, fixes[1]) {
		t.Errorf("a release (%d):\n%s", code, out)
	}
	if after, _ := os.ReadDir(filepath.Join(s.base, "releases")); len(after) != len(releases) {
		t.Errorf("a refused release left one: %d, %d before", len(after), len(releases))
	}
	if _, errs, code := s.runIO(s.env, nil, "@prod", "--export", "db"); code != 0 || !strings.Contains(errs, "the import of db into this environment did not complete: exporting the data as it is") {
		t.Errorf("--export (%d):\n%s", code, errs)
	}
	os.Remove(s.imported)
	if _, errs, code := s.runIO(s.env, []byte("files\n"), "@prod", "--import", "app", "--yes"); code == 0 || !strings.Contains(errs, "only db can be imported until one does: nothing imported") || fileExists(s.imported) {
		t.Errorf("another service's import (%d):\n%s", code, errs)
	}
	s.logs()

	// One whose restore fails keeps both.
	if _, errs, code := s.runIO(append(s.env, "FAIL_START=shop-prod"), []byte("rows\n"), "@prod", "--import", "db", "--yes"); code == 0 || s.mark() == nil || s.record() == "" || !strings.Contains(errs, "the import completed, and what it stopped did not all come back: the mark stays until it does") {
		t.Errorf("a complete import whose restore fails (%d), mark %+v, record %q:\n%s", code, s.mark(), s.record(), errs)
	}
	// The retry, complete: what the record holds starts (db up alone for
	// its import, never stopped again after it: the earlier import
	// stopped it), then both go.
	_, out, code = s.runIO(s.env, []byte("rows\n"), "@prod", "--import", "db", "--yes")
	docker, _ = s.logs()
	if code != 0 || s.mark() != nil || fileExists(filepath.Join(s.base, syncState)) || readString(s.imported) != "import db into shop-prod\nrows\n" {
		t.Fatalf("the retry (%d), mark %+v, record %q:\n%s", code, s.mark(), s.record(), out)
	}
	if !strings.Contains(docker, "up -d --wait --no-deps db") || !strings.Contains(docker, " start app worker\n") || strings.Contains(out, "stopping db again") || len(s.stopped()) > 0 {
		t.Errorf("the retry, stopped %v:\n%s\n%s", s.stopped(), out, docker)
	}
	// Its up said first, compose's lines after it never read as the step
	// before's (a sync's export on the parent).
	if i, j := strings.Index(out, "devopsy: starting db to import into it\n"), strings.Index(out, "running 'devopsy --capability data import db'"); i < 0 || j < i {
		t.Errorf("the up for its import not said before the import:\n%s", out)
	}
}

// Before its first write an import changes nothing for good: a bad tar
// or a stop that fails restores the set, the session closed before the
// byte the first write waits for imports nothing, and none of them leaves
// a mark. A devopsy killed between the stop and that byte leaves the
// record, which its script, the lock still held, restores at once.
func TestImportBeforeFirstWrite(t *testing.T) {
	t.Parallel()
	s := newImportSetup(t)
	write(t, s.log+".shop-prod", "FAKE_DB=mnt+own\n", 0o644)
	// app depends on db: both down for db's import, both back.
	if _, out, code := s.runIO(s.env, []byte("not a tar"), "@prod", "--import", "db", "--yes"); code == 0 || !strings.Contains(out, "stdin is not a complete tar") {
		t.Errorf("a bad tar (%d):\n%s", code, out)
	}
	if _, out, code := s.runIO(append(s.env, "FAIL_STOP=shop-prod"), tarOf(t, map[string]string{"db/x": "x"}), "@prod", "--import", "db", "--yes"); code == 0 || !strings.Contains(out, "devopsy: stopping db (own) and app (depends on db)") || !strings.Contains(out, "devopsy: starting db and app") {
		t.Errorf("a stop that fails (%d):\n%s", code, out)
	}
	if s.mark() != nil || fileExists(filepath.Join(s.base, syncState)) || len(s.stopped()) > 0 {
		t.Errorf("after: mark %+v, record %q, stopped %v", s.mark(), s.record(), s.stopped())
	}

	// A session closed before the byte: the set back, nothing imported.
	write(t, s.log+".shop-prod", "FAKE_DB=stream\nFAKE_APP=mnt+import\n", 0o644)
	prod := filepath.Join(s.base, "current")
	server := exec.Command(binary, "--import", "db", "--yes")
	server.Dir = prod
	server.Env = append(append(append([]string{}, s.syncSetup.env...), s.env...), "PWD="+prod, "COMPOSE_PROJECT_NAME=shop-prod", remote.ImportEndEnv+"=END")
	server.Stdin = strings.NewReader("rows\nEND")
	out, err := server.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "the session ended before the import started: nothing imported") || fileExists(s.imported) || s.mark() != nil || len(s.stopped()) > 0 {
		t.Errorf("no byte (%v), stopped %v:\n%s", err, s.stopped(), out)
	}
	s.logs()

	// Killed between the stop and the byte (here, its stream's up): no
	// mark, and its script, still holding the lock, starts what the
	// record names it stopped, and says so.
	up := filepath.Join(s.tmp, "up")
	cmd, errs := s.start([]string{"FAKE_UP_WAIT=" + up}, []byte("rows\n"), "@prod", "--import", "db", "--yes")
	waitFile(t, up, "the import's up", startWait, errs.String)
	pid, err := strconv.Atoi(strings.TrimSpace(readString(up)))
	if err != nil {
		t.Fatal(err)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	write(t, up+".go", "", 0o644)
	_ = cmd.Wait()
	if s.mark() != nil || fileExists(filepath.Join(s.base, syncState)) || slices.Contains(s.stopped(), "app") || !strings.Contains(errs.String(), "killed (137) before its first write: nothing imported") {
		t.Fatalf("killed before the byte: mark %+v, record %q, stopped %v:\n%s", s.mark(), s.record(), s.stopped(), errs)
	}
	if _, out, code := s.runIO(s.env, []byte("rows\n"), "@prod", "--import", "db", "--yes"); code != 0 || fileExists(filepath.Join(s.base, syncState)) || slices.Contains(s.stopped(), "app") {
		t.Errorf("the next import (%d), record %q, stopped %v:\n%s", code, s.record(), s.stopped(), out)
	}
}

// behindTheDoor is a run of devopsy on prod's server as a project user, with its stdin and
// arguments: its docker devopsy itself, the door's client, and sudo the door, a script whose
// body is sudo.
func (s *importSetup) behindTheDoor(sudo string) func(stdin string, args ...string) (string, int) {
	t := s.t
	t.Helper()
	door := t.TempDir()
	if err := os.Symlink(binary, filepath.Join(door, "docker")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(door, "sudo"), "#!/bin/sh\n"+sudo, 0o755)
	prod := filepath.Join(s.base, "current")
	return func(stdin string, args ...string) (string, int) {
		t.Helper()
		server := exec.Command(binary, args...)
		server.Dir = prod
		server.Env = append(append(append([]string{}, s.syncSetup.env...), s.env...), "PWD="+prod, "COMPOSE_PROJECT_NAME=shop-prod")
		for i, kv := range server.Env {
			if p, ok := strings.CutPrefix(kv, "PATH="); ok {
				server.Env[i] = "PATH=" + door + ":" + p
			}
		}
		server.Stdin = strings.NewReader(stdin)
		out, err := server.CombinedOutput()
		var ee *exec.ExitError
		if err != nil && !errors.As(err, &ee) {
			t.Fatal(err)
		}
		return string(out), server.ProcessState.ExitCode()
	}
}

// An import on a target asks the server's door's judge for what it would start again, before
// its stdin is read (here a tar it would refuse): a refusal there imports nothing and stops
// nothing, and ends on one error, the judge's, its outcome after it as info.
func TestImportJudgedBeforeStdin(t *testing.T) {
	t.Parallel()
	if syscall.Access(dockerSocket, 2) == nil {
		t.Skip("this machine's Docker socket is writable: every user here reaches Docker")
	}
	s := newImportSetup(t)
	write(t, s.log+".shop-prod", "FAKE_DB=mnt+own\n", 0o644)
	// Behind the door: sudo the door, whose judge refuses, with the exit door/exit holds when
	// there is one.
	exit := filepath.Join(s.tmp, "exit")
	server := s.behindTheDoor("for a; do\n  [ \"$a\" != judge ] || { echo 'devopsy: error: refused by the judge' >&2; exit \"$(cat '" + exit + "' 2>/dev/null || echo 2)\"; }\n  [ \"$a\" != uids ] || { echo '2000000001 1900000001'; exit 0; }\ndone\nexit 0\n")
	judged := func() (string, int) { return server("not a tar", "--import", "db", "--yes") }
	out, code := judged()
	if code == 0 || !strings.Contains(out, "devopsy: error: refused by the judge\ndevopsy: nothing imported\n") || strings.Count(out, "devopsy: error: ") != 1 || strings.Contains(out, "not a complete tar") || len(s.stopped()) > 0 {
		t.Errorf("refused by the judge (%d), stopped %v:\n%s", code, s.stopped(), out)
	}
	// A judge whose wait ran out (the door's doorWaitRanOut) is --check-start's
	// remote.LockGaveUpExit, and the import's exit too: nothing was read, stopped or imported, as
	// at its images lock's wait right after (importLandingCheck, lockGaveUp).
	write(t, exit, "5\n", 0o644)
	if out, code := judged(); code != remote.LockGaveUpExit || !strings.Contains(out, "devopsy: nothing imported\n") || len(s.stopped()) > 0 {
		t.Errorf("a judge whose wait ran out: exit %d, want %d, stopped %v:\n%s", code, remote.LockGaveUpExit, s.stopped(), out)
	}
}

// A request the door refuses as it is handed over, a docker of devopsy's own (an export's run,
// its compose stop), is said once, by the door: devopsy reads the door's lines apart
// (dockerSaying), so what it then says of that failure is its outcome, as info.
func TestDoorsRefusalOfARequestIsOneError(t *testing.T) {
	t.Parallel()
	if syscall.Access(dockerSocket, 2) == nil {
		t.Skip("this machine's Docker socket is writable: every user here reaches Docker")
	}
	s := newImportSetup(t)
	// app stops for its own export.
	write(t, s.log+".shop-prod", "FAKE_DB=stream\nFAKE_APP=mnt+own\nFAKE_WORKER=none\n", 0o644)
	refusal := "devopsy: error: refused for now: another request's write did not end in 10 seconds: try again"
	said, refuse := filepath.Join(s.tmp, "said"), filepath.Join(s.tmp, "refuse")
	write(t, said, refusal+"\n", 0o644)
	// The door refuses the request handed over that refuse matches (a case pattern on sudo's
	// words), said as the door says it; it answers the uids, has app running, and passes
	// anything else with nothing said.
	server := s.behindTheDoor(`case " $* " in *" --door uids "*) echo '2000000001 1900000001'; exit 0 ;; esac
refused=$(cat ` + remote.Quote(refuse) + `)
case " $* " in $refused)
` + doorSays(said) + `  exit 1 ;;
esac
case " $* " in *" --door compose "*" ps "*) echo '{"Service":"app","State":"running"}' ;; esac
exit 0
`)
	tar := string(tarOf(t, map[string]string{"storage/file.txt": "imported\n"}))
	for _, c := range []struct {
		what, refused, outcome, stdin string
		args                          []string
	}{
		{"an export's run", "* --door request * run * --name devopsy-export-*", "devopsy: export app: ", "", []string{cli.ExportFlag, "app"}},
		{"an export's compose stop", "* --door compose * stop *", "devopsy: export app: stopping app: ", "", []string{cli.ExportFlag, "app"}},
		{"an import's run", "* --door request * run * --name devopsy-import-*", "devopsy: import app: ", tar, []string{cli.ImportFlag, "app", "--yes"}},
	} {
		write(t, refuse, c.refused+"\n", 0o644)
		out, code := server(c.stdin, c.args...)
		if code != 1 || strings.Count(out, "devopsy: error: ") != 1 || !strings.Contains(out, refusal+"\n") || !strings.Contains(out, "\n"+c.outcome) {
			t.Errorf("the door refusing %s (%d), said:\n%s", c.what, code, out)
		}
	}
}

// An import failing whose end's own stop then fails partway (FAIL_STOP: its
// services stopped all the same, as a stop cut off can be) still records
// what it stopped: the retry that completes starts what the record holds,
// and what it left out would stay down with the mark gone.
func TestImportEndStopFailsStillRecorded(t *testing.T) {
	t.Parallel()
	s := newImportSetup(t)
	settings := s.log + ".shop-prod"
	before := readString(settings)
	failing := filepath.Join(s.tmp, "failing")
	write(t, failing, "", 0o644)
	write(t, filepath.Join(s.base, "current", ".devopsy", "capabilities", "data", "import"), "#!/bin/sh\nif [ -e "+failing+" ]; then cat >/dev/null; echo FAIL_STOP=shop-prod >>"+settings+"; exit 4; fi\n"+strings.TrimPrefix(importHook, "#!/bin/sh\n"), 0o755)
	s.logs()
	_, errs, code := s.runIO(s.env, []byte("rows\n"), "@prod", "--import", "db", "--yes")
	docker, _ := s.logs()
	if code == 0 || s.mark() == nil {
		t.Fatalf("the failed import (%d), mark %+v:\n%s\n%s", code, s.mark(), errs, docker)
	}
	down := s.stopped()
	if len(down) == 0 {
		t.Fatalf("nothing stopped by the failed import's end:\n%s\n%s", errs, docker)
	}
	for _, d := range down {
		if !strings.Contains(s.record(), "stop "+d+" ") {
			t.Errorf("%s is down, and not in the record %q:\n%s", d, s.record(), errs)
		}
		if !strings.Contains(errs, d) || !strings.Contains(errs, "stay down") {
			t.Errorf("%s is down, and not said to stay down:\n%s", d, errs)
		}
	}
	if err := os.Remove(failing); err != nil {
		t.Fatal(err)
	}
	write(t, settings, before, 0o644)
	_, errs, code = s.runIO(s.env, []byte("rows\n"), "@prod", "--import", "db", "--yes")
	if code != 0 || s.mark() != nil {
		t.Fatalf("the retry (%d), mark %+v:\n%s", code, s.mark(), errs)
	}
	if left := s.stopped(); len(left) != 0 {
		t.Errorf("the import completed and its mark went, with %v left down:\n%s", left, errs)
	}
}

// An import whose landing fails and whose end's stop then fails too says both,
// keeps the mark and records what it stopped: never a quiet completion.
func TestImportLandingAndEndFail(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	current := filepath.Join(s.root, "shop", "prod", "current")
	base := filepath.Join(s.root, "shop", "prod")
	list := releaseFile(t, current, images.ListFile)
	write(t, list, "shop-prod-app\tsha256:own\tapp\tpulled\tshop-prod-app@sha256:own\t\t\t11.8\tlatest\n", 0o644)
	write(t, filepath.Join(base, images.HistoryFile), "1\tapp\tran\tshop-prod-app\tsha256:own\tshop-prod-app@sha256:own\t11.8\tlatest\n", 0o644)
	write(t, filepath.Join(s.mnt("prod"), "storage", "file.txt"), "at 11.8\n", 0o644)
	env := []string{"FAKE_APP_VERSION=11.8", "FAKE_IMAGES=sha256:own=shop-prod-app@sha256:own sha256:twelve=shop-prod-app@sha256:twelve", "FAKE_NAMES=shop-prod-app=sha256:own"}
	out, errs, code := s.runIO(env, nil, "@prod", "--export", "app")
	if code != 0 {
		t.Fatalf("@prod --export app (%d):\n%s", code, errs)
	}
	// Since: the restart held app on release 2's 12.1 image.
	write(t, list, "shop-prod-app\tsha256:twelve\tapp\tpulled\tshop-prod-app@sha256:twelve\t\t\t12.1\tlatest\tshop-prod-app\tsha256:own\t\tshop-prod-app@sha256:own\t11.8\tlatest\n", 0o644)
	write(t, releaseFile(t, current, images.ComposeFile), "services:\n  \"app\":\n    image: \"shop-prod-app@sha256:twelve\"\n    labels:\n      \"devopsy.digest\": \"shop-prod-app@sha256:twelve\"\n      \"devopsy.held\": \"2\"\n", 0o644)
	write(t, filepath.Join(base, images.HistoryFile), "1\tapp\tran\tshop-prod-app\tsha256:own\tshop-prod-app@sha256:own\t11.8\tlatest\n2\tapp\tran\tshop-prod-app\tsha256:twelve\tshop-prod-app@sha256:twelve\t12.1\tlatest\n", 0o644)
	// Its own name gone and the registry out of reach: the history taken
	// over, the hold not derived, which the failure says and --resolved
	// derives (review: --resolved found the history taken over and
	// derived nothing, the held image starting on the imported data).
	gone := []string{"FAKE_APP_VERSION=11.8", "FAKE_IMAGES=sha256:own=shop-prod-app@sha256:own sha256:twelve=shop-prod-app@sha256:twelve", "FAIL_PULL=1", "FAKE_GONE=shop-prod-app"}
	flag := filepath.Join(t.TempDir(), "written")
	s.logs()
	_, errs, code = s.runIO(append(gone, "FAKE_EXTRACT_BREAK="+flag, "FAIL_STOP_IF="+flag), out, "@prod", "--import", "app", "--yes")
	docker, _ := s.logs()
	if code == 0 || readMark(base) == nil || !strings.Contains(errs, "the import of app completed, but") || !strings.Contains(errs, "stopping app: exit status 1") {
		t.Errorf("a landing and a stop both failing (%d), mark %+v:\n%s\n%s", code, readMark(base), errs, docker)
	}
	if rec := readString(filepath.Join(base, syncState)); !strings.Contains(rec, "stop app ") {
		t.Errorf("app left out of the record %q:\n%s\n%s", rec, errs, docker)
	}
}

// A stop that fails before the first write, with the start bringing them back
// failing too: nothing imported and no mark, what is down recorded, and the next
// import that completes starts it.
func TestImportBeforeWriteStartFails(t *testing.T) {
	t.Parallel()
	s := newImportSetup(t)
	s.logs()
	_, errs, code := s.runIO(append([]string{"FAIL_STOP=shop-prod", "FAIL_START=shop-prod"}, s.env...), []byte("rows\n"), "@prod", "--import", "db", "--yes")
	docker, _ := s.logs()
	if code == 0 || s.mark() != nil || fileExists(s.imported) {
		t.Fatalf("(%d), mark %+v, imported %v:\n%s\n%s", code, s.mark(), fileExists(s.imported), errs, docker)
	}
	if !strings.Contains(errs, "stopping app: exit status 1: nothing imported") || !strings.Contains(errs, "devopsy: error: app stays down\ndevopsy: | the next release or import here starts it\n") || !strings.Contains(errs, "$ devopsy @prod up -d\n") {
		t.Errorf("what it says:\n%s", errs)
	}
	down := s.stopped()
	if len(down) == 0 {
		t.Fatalf("nothing down, nothing to test:\n%s\n%s", errs, docker)
	}
	for _, d := range down {
		if !strings.Contains(s.record(), "stop "+d+" ") {
			t.Errorf("%s is down, and not in the record %q", d, s.record())
		}
	}
	_, errs, code = s.runIO(s.env, []byte("rows\n"), "@prod", "--import", "db", "--yes")
	if code != 0 || s.mark() != nil || len(s.stopped()) != 0 {
		t.Errorf("the next import (%d), mark %+v, down %v:\n%s", code, s.mark(), s.stopped(), errs)
	}

	// The next release too, as it says.
	s = newImportSetup(t)
	if _, errs, code := s.runIO(append([]string{"FAIL_STOP=shop-prod", "FAIL_START=shop-prod"}, s.env...), []byte("rows\n"), "@prod", "--import", "db", "--yes"); code == 0 || len(s.stopped()) == 0 {
		t.Fatalf("(%d), down %v:\n%s", code, s.stopped(), errs)
	}
	if out, code := s.run(nil, "@prod", "--release"); code != 0 || len(s.stopped()) != 0 {
		t.Errorf("the next release (%d), down %v:\n%s", code, s.stopped(), out)
	}
}

// The session lost once the load runs: the operator is told it was under way
// and how to see how it ends, and the import completes on the server.
func TestImportSessionLostWhileRunning(t *testing.T) {
	t.Parallel()
	s := newImportSetup(t)
	wait := filepath.Join(s.tmp, "hook")
	cmd, errs := s.start([]string{"FAKE_HOOK_WAIT=" + wait, "FAKE_SSH_LOST_RUNNING=" + wait}, []byte("rows\n"), "@prod", "--import", "db", "--yes")
	_ = s.wait(cmd, errs, "a session lost during the load")
	if code := cmd.ProcessState.ExitCode(); code == 0 || !strings.Contains(errs.String(), "the import was under way there") || !strings.Contains(errs.String(), "see how it ends:\ndevopsy: | $ devopsy @prod --status") {
		t.Errorf("a session lost during the load (%d):\n%s", code, errs)
	}
	write(t, wait+".go", "", 0o644)
	for deadline := time.Now().Add(10 * time.Second); s.mark() != nil || fileExists(filepath.Join(s.base, remote.SyncImportingFile)); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the import did not complete once its session was lost: mark %+v, record %q", s.mark(), s.record())
		}
	}
	if readString(s.imported) != "import db into shop-prod\nrows\n" || slices.Contains(s.stopped(), "app") {
		t.Errorf("after its session was lost: %q, stopped %v", readString(s.imported), s.stopped())
	}
}

// An import's session lost well after a first Ctrl-C (devopsy told the import goes on and
// still shows it) says the loss, exit 255: only a 255 within remote.InterruptGrace of an
// interrupt is that interrupt's end.
func TestImportLostLongAfterAFirstCtrlCSaysLost(t *testing.T) {
	t.Parallel()
	s := newImportSetup(t)
	hook := filepath.Join(s.tmp, "hook")
	lost := filepath.Join(s.tmp, "lost")
	cmd, log := s.startLogged([]string{"FAKE_HOOK_WAIT=" + hook, "FAKE_SSH_LOST_RUNNING=" + lost}, []byte("rows\n"), "@prod", "--import", "db", "--yes")
	defer write(t, hook+".go", "", 0o644)
	waitFile(t, hook, "the import's hook", startWait, func() string { return readString(log) })
	_ = cmd.Process.Signal(syscall.SIGINT)
	waitText(t, log, "goes on by itself", "the first Ctrl-C taken")
	// The loss comes of nothing the operator did, well past the interrupt's own signal.
	time.Sleep(4 * remote.InterruptGrace)
	write(t, lost, "", 0o644)
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		_ = cmd.Process.Kill()
		<-done
		t.Fatalf("the import's session never ended:\n%s", readString(log))
	}
	if code := cmd.ProcessState.ExitCode(); code != sshLost || !strings.Contains(readString(log), "the import was under way there") {
		t.Errorf("a session lost long after a first Ctrl-C (%d), want 255 and the loss said:\n%s", code, readString(log))
	}
	// The import completes on the server before the test's directories go.
	write(t, hook+".go", "", 0o644)
	for deadline := time.Now().Add(10 * time.Second); s.mark() != nil || fileExists(filepath.Join(s.base, remote.SyncImportingFile)); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the import did not complete once its session was lost: mark %+v, record %q", s.mark(), s.record())
		}
	}
}

// What a tar carries against the service's labels: a name in mnt, a volume,
// or the refusal.
func TestImportEntries(t *testing.T) {
	t.Parallel()
	s := cli.SyncService{Name: "app", Dirs: []string{"storage"}, Excluded: []string{"private"}, Volumes: []cli.Volume{{Key: "dbdata"}}}
	for _, c := range []struct {
		name, member string
		names        []string
		volume       string
		refused      string
	}{
		{name: "an entry in mnt", member: "storage/x", names: []string{"storage"}},
		{name: "a volume", member: "dbdata/x", volume: "dbdata"},
		{name: "a volume as a file", member: "dbdata", refused: "the tar carries dbdata as a file, and it is the volume dbdata here: nothing imported"},
		{name: "excluded", member: "private/x", refused: "the tar carries private, which app's " + cli.DataExcludeLabel + " leaves out here: nothing imported"},
		{name: "foreign", member: "other/x", refused: "the tar carries other, which is not app's data (mnt/storage, the volume dbdata): nothing imported"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			entries, err := tarEntriesIn(bytes.NewReader(tarOf(t, map[string]string{c.member: "x"})))
			if err != nil {
				t.Fatal(err)
			}
			names, err := importEntries(entries, s, []cli.SyncService{s})
			if c.refused != "" {
				if err == nil || err.Error() != c.refused {
					t.Errorf("refusal %v, want %q", err, c.refused)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(names, c.names) {
				t.Errorf("names %v, want %v", names, c.names)
			}
			got := ""
			if entries[0].volume != nil {
				got = entries[0].volume.Key
			}
			if got != c.volume {
				t.Errorf("volume %q, want %q", got, c.volume)
			}
		})
	}
}

// A Ctrl-C while stdin is still coming imports nothing: no stop, no spool
// left, its words.
func TestImportInterruptedReadingStdin(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	cmd := exec.Command(binary, "--import", "app")
	cmd.Dir, cmd.Env, cmd.Stdin = s.project, s.env, r
	var errs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &errs, &errs
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(startWait); len(importSpools(s.dot)) == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Fatalf("no spool:\n%s", errs.String())
		}
	}
	_ = cmd.Process.Signal(syscall.SIGINT)
	// Bounded: stdin stays open, so an interrupt that does nothing would
	// hang here, and the package's results with it.
	timer := time.AfterFunc(10*time.Second, func() { _ = cmd.Process.Kill() })
	defer timer.Stop()
	_ = cmd.Wait()
	if code := cmd.ProcessState.ExitCode(); code != 130 || !strings.Contains(errs.String(), "interrupted while reading stdin: nothing imported") || len(importSpools(s.dot)) != 0 {
		t.Errorf("a Ctrl-C reading stdin (%d), spools %v:\n%s", code, importSpools(s.dot), errs.String())
	}
	if docker, _ := s.logs(); strings.Contains(docker, " stop ") {
		t.Errorf("stopped something:\n%s", docker)
	}
}

// The operator's side of an import on a target: the server's marker never
// shows; a Ctrl-C before it imports nothing, the set comes back; one
// after it says the import goes on, and it does; a session gone after it
// (devopsy killed) leaves the import to complete on its own.
func TestImportSession(t *testing.T) {
	t.Parallel()
	s := newImportSetup(t)
	// Interrupted while the server stops app, before the first write.
	stop := filepath.Join(s.tmp, "stop")
	cmd, errs := s.start([]string{"FAKE_STOP_WAIT=" + stop}, []byte("rows\n"), "@prod", "--import", "db", "--yes")
	waitFile(t, stop, "the import's stop", startWait, errs.String)
	_ = cmd.Process.Signal(syscall.SIGINT)
	time.Sleep(300 * time.Millisecond)
	write(t, stop+".go", "", 0o644)
	_ = s.wait(cmd, errs, "a Ctrl-C before the first write")
	if code := cmd.ProcessState.ExitCode(); code != 130 || !strings.Contains(errs.String(), "interrupted: nothing imported into @prod") || fileExists(s.imported) || s.mark() != nil || slices.Contains(s.stopped(), "app") {
		t.Errorf("a Ctrl-C before the first write (%d), stopped %v:\n%s", code, s.stopped(), errs)
	}
	os.Remove(stop)
	os.Remove(stop + ".go")

	// Interrupted during the load: it goes on, and completes.
	wait := filepath.Join(s.tmp, "hook")
	cmd, errs = s.start([]string{"FAKE_HOOK_WAIT=" + wait}, []byte("rows\n"), "@prod", "--import", "db", "--yes")
	waitFile(t, wait, "the import's hook", startWait, errs.String)
	_ = cmd.Process.Signal(syscall.SIGINT)
	time.Sleep(300 * time.Millisecond)
	write(t, wait+".go", "", 0o644)
	if err := s.wait(cmd, errs, "a Ctrl-C during the load"); err != nil || !strings.Contains(errs.String(), "interrupted: the import of db on @prod goes on by itself") || !strings.Contains(errs.String(), "Ctrl-C again ends the session, not the import of db") || readString(s.imported) != "import db into shop-prod\nrows\n" || s.mark() != nil {
		t.Errorf("a Ctrl-C during the load (%v), mark %+v:\n%s", err, s.mark(), errs)
	}
	if strings.Contains(errs.String(), remote.ImportMarker) {
		t.Errorf("the marker shows:\n%s", errs)
	}
	os.Remove(wait)
	os.Remove(wait + ".go")
	os.Remove(s.imported)

	// A second Ctrl-C during the load ends the session, and only that.
	cmd, errs = s.start([]string{"FAKE_HOOK_WAIT=" + wait}, []byte("rows\n"), "@prod", "--import", "db", "--yes")
	waitFile(t, wait, "the import's hook", startWait, errs.String)
	_ = cmd.Process.Signal(syscall.SIGINT)
	for deadline := time.Now().Add(startWait); !strings.Contains(errs.String(), "goes on by itself"); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the first Ctrl-C said nothing:\n%s", errs)
		}
	}
	_ = cmd.Process.Signal(syscall.SIGINT)
	_ = s.wait(cmd, errs, "a second Ctrl-C during the load")
	if !strings.Contains(errs.String(), "the session is ended: the import of db on @prod goes on by itself") {
		t.Errorf("a second Ctrl-C during the load:\n%s", errs)
	}
	write(t, wait+".go", "", 0o644)
	for deadline := time.Now().Add(10 * time.Second); s.mark() != nil || fileExists(filepath.Join(s.base, remote.SyncImportingFile)); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the import did not complete after a second Ctrl-C: mark %+v, record %q", s.mark(), s.record())
		}
	}
	os.Remove(wait)
	os.Remove(wait + ".go")
	os.Remove(s.imported)

	// devopsy killed during the load: the session's end interrupts
	// nothing on the server.
	cmd, errs = s.start([]string{"FAKE_HOOK_WAIT=" + wait}, []byte("rows\n"), "@prod", "--import", "db", "--yes")
	waitFile(t, wait, "the import's hook", startWait, errs.String)
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	write(t, wait+".go", "", 0o644)
	for deadline := time.Now().Add(10 * time.Second); s.mark() != nil || fileExists(filepath.Join(s.base, remote.SyncImportingFile)); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the import did not complete once its session went: mark %+v, record %q", s.mark(), s.record())
		}
	}
	if readString(s.imported) != "import db into shop-prod\nrows\n" || slices.Contains(s.stopped(), "app") {
		t.Errorf("after its session went: %q, stopped %v", readString(s.imported), s.stopped())
	}
}

// The import's hook loads only once its group is in the record, so the
// next lock-taker can end it: a devopsy killed between starting the hook
// and recording it left a loader nobody knew of, which the next import
// ran beside (seen on a loaded macOS runner). Recording it failing here,
// the hook never runs and the import fails, its mark kept.
//
// Bug: the hook started first and the record came after, its failure
// ignored, so the hook loaded unrecorded.
func TestImportHookWaitsForItsRecord(t *testing.T) {
	t.Parallel()
	s := newImportSetup(t)
	env := append(slices.Clone(s.env), "FAKE_UP_MKDIR="+filepath.Join(s.base, syncState+".tmp"))
	_, out, code := s.runIO(env, []byte("rows\n"), "@prod", "--import", "db", "--yes")
	if code == 0 || fileExists(s.imported) || fileExists(filepath.Join(s.tmp, "hook.pid")) || !s.mark().IsImport() || !strings.Contains(out, "recording the services to restore") {
		t.Errorf("an unrecorded hook (%d), imported %v, mark %+v:\n%s", code, fileExists(s.imported), s.mark(), out)
	}
}

// killWithScript kills the import's devopsy and its script outright, as a
// shell killed with it: while the script lives it ends the import itself.
func killWithScript(t *testing.T, server int) {
	t.Helper()
	parent, err := exec.Command("ps", "-o", "ppid=", "-p", strconv.Itoa(server)).Output()
	if err != nil {
		t.Fatal(err)
	}
	script, _ := strconv.Atoi(strings.TrimSpace(string(parent)))
	_ = syscall.Kill(script, syscall.SIGKILL)
	_ = syscall.Kill(server, syscall.SIGKILL)
}

// An import's devopsy killed outright on the server, its hook still loading:
// its script, which lives on, ends the hook and stops the service and what
// depends on it, recorded, so what the mark says is so. The next import of that
// service would otherwise be all that does, and a release is refused before it.
func TestImportKilledScriptEndsWriter(t *testing.T) {
	t.Parallel()
	s := newImportSetup(t)
	wait := filepath.Join(s.tmp, "hook")
	cmd, errs := s.start([]string{"FAKE_HOOK_WAIT=" + wait}, []byte("rows\n"), "@prod", "--import", "db", "--yes")
	waitFile(t, wait, "the import's hook", startWait, errs.String)
	hook, _ := strconv.Atoi(strings.TrimSpace(readString(filepath.Join(s.tmp, "hook.pid"))))
	server, _ := strconv.Atoi(strings.TrimSpace(readString(filepath.Join(s.tmp, "hook.ppid"))))
	defer func(pid int) { _ = syscall.Kill(-pid, syscall.SIGKILL) }(hook)
	_ = syscall.Kill(server, syscall.SIGKILL)
	_ = s.wait(cmd, errs, "the killed import's session")
	if !s.mark().IsImport() || !strings.Contains(errs.String(), "did not complete") {
		t.Fatalf("after the kill: mark %+v:\n%s", s.mark(), errs)
	}
	if err := syscall.Kill(hook, 0); err == nil && isDataImport(hook, "shop-prod") {
		t.Errorf("the hook still loads:\n%s", errs)
	}
	down := s.stopped()
	for _, want := range []string{"db", "app"} {
		if !slices.Contains(down, want) {
			t.Errorf("%s runs on a data the mark says may be partial (down: %v):\n%s", want, down, errs)
		}
	}
	if strings.Contains(s.record(), "writer ") {
		t.Errorf("the record still names a writer: %q", s.record())
	}
	// The way out still is one.
	os.Remove(wait)
	if _, out, code := s.runIO(s.env, []byte("rows\n"), "@prod", "--import", "db", "--yes"); code != 0 || s.mark() != nil || len(s.stopped()) != 0 {
		t.Errorf("the next import (%d), mark %+v, down %v:\n%s", code, s.mark(), s.stopped(), out)
	}
}

// A devopsy killed outright mid-load leaves the mark and the record, its
// hook loading on; the next import of that service ends that hook (on
// Linux, by its process group, recorded) and the project's import
// containers before anything else, and goes on.
func TestImportLeftoverWriter(t *testing.T) {
	t.Parallel()
	s := newImportSetup(t)
	wait := filepath.Join(s.tmp, "hook")
	cmd, errs := s.start([]string{"FAKE_HOOK_WAIT=" + wait}, []byte("rows\n"), "@prod", "--import", "db", "--yes")
	waitFile(t, wait, "the import's hook", startWait, errs.String)
	hook, _ := strconv.Atoi(strings.TrimSpace(readString(filepath.Join(s.tmp, "hook.pid"))))
	server, _ := strconv.Atoi(strings.TrimSpace(readString(filepath.Join(s.tmp, "hook.ppid"))))
	defer func(pid int) { _ = syscall.Kill(-pid, syscall.SIGKILL) }(hook)
	killWithScript(t, server)
	_ = cmd.Wait()
	if !s.mark().IsImport() || !strings.Contains(s.record(), "writer "+strconv.Itoa(hook)+"\n") {
		t.Fatalf("after a kill: mark %+v, record %q:\n%s", s.mark(), s.record(), errs)
	}
	// A recorded group that is another environment's import now (its
	// pid reused after a reboot): left alone.
	other := exec.Command("sh", "-c", "sleep 30; :", "/srv/shop/staging/current/.devopsy/capabilities/data/import")
	other.Env = []string{"COMPOSE_PROJECT_NAME=shop-staging", "PATH=" + os.Getenv("PATH")}
	other.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	otherEnded := make(chan error, 1)
	go func() { otherEnded <- other.Wait() }()
	defer func() { _ = syscall.Kill(-other.Process.Pid, syscall.SIGKILL) }()
	write(t, filepath.Join(s.base, syncState), s.record()+"writer "+strconv.Itoa(other.Process.Pid)+"\n", 0o644)
	write(t, s.log+".shop-prod", "FAKE_DB=stream\nFAKE_APP=mnt+import\nFAKE_WORKER=none\nFAKE_LEFT='devopsy-import-shop-prod-123-extract-0:shop-prod:import devopsy-import-shop-prod-123-owners-0:shop-prod:import devopsy-import-shop-prod-eu-9-extract-0:shop-prod-eu:import devopsy-import-shop-prod-1-9-owners-0:shop-prod-1:import'\n", 0o644)
	s.logs()
	os.Remove(wait)
	_, out, code := s.runIO(s.env, []byte("rows\n"), "@prod", "--import", "db", "--yes")
	docker, _ := s.logs()
	if code != 0 || s.mark() != nil || !strings.Contains(docker, "rm -f devopsy-import-shop-prod-123-extract-0 devopsy-import-shop-prod-123-owners-0\n") || strings.Contains(docker, "shop-prod-eu-9") || strings.Contains(docker, "shop-prod-1-9") {
		t.Errorf("the next import (%d), mark %+v:\n%s\n%s", code, s.mark(), out, docker)
	}
	// The killed import's spool (a whole dump, in the environment's
	// directory) goes with the next import of its service: only a sync's
	// finish removed spools, and nothing else ever would.
	if spools, _ := filepath.Glob(filepath.Join(s.base, remote.StreamSpoolPrefix+"*")); len(spools) > 0 {
		t.Errorf("the killed import's spool is left after the next import: %v", spools)
	}
	// Gone, or a zombie nothing reaps (a container's init may not).
	if runtime.GOOS == "linux" {
		if stat, err := os.ReadFile("/proc/" + strconv.Itoa(hook) + "/stat"); err == nil {
			if _, rest, _ := strings.Cut(string(stat), ") "); !strings.HasPrefix(rest, "Z") {
				t.Errorf("the leftover hook still runs:\n%s", out)
			}
		}
	}
	select {
	case <-otherEnded:
		t.Errorf("another environment's import, its group recorded, was ended:\n%s", out)
	default:
	}

	// db down before: brought up for the import, killed with it, it is
	// stopped again and never started by what resolves it.
	write(t, s.log+".shop-prod", "FAKE_DB=stream\nFAKE_APP=mnt+import\nFAKE_WORKER=none\nFAKE_DB_DOWN=1\n", 0o644)
	cmd, errs = s.start([]string{"FAKE_HOOK_WAIT=" + wait}, []byte("rows\n"), "@prod", "--import", "db", "--yes")
	waitFile(t, wait, "the second import's hook", startWait, errs.String)
	hook, _ = strconv.Atoi(strings.TrimSpace(readString(filepath.Join(s.tmp, "hook.pid"))))
	server, _ = strconv.Atoi(strings.TrimSpace(readString(filepath.Join(s.tmp, "hook.ppid"))))
	defer func(pid int) { _ = syscall.Kill(-pid, syscall.SIGKILL) }(hook)
	killWithScript(t, server)
	_ = cmd.Wait()
	if !strings.Contains(s.record(), "writer "+strconv.Itoa(hook)+" down\n") {
		t.Fatalf("a killed import of a db down before: record %q:\n%s", s.record(), errs)
	}
	os.Remove(wait)
	s.logs()
	_, out, code = s.runIO(nil, nil, "@prod", "--import", "db", "--resolved", "--yes")
	docker, _ = s.logs()
	if code != 0 || strings.Contains(docker, " start db") || !slices.Contains(s.stopped(), "db") {
		t.Errorf("resolved after a killed import of a db down before (%d), stopped %v:\n%s\n%s", code, s.stopped(), out, docker)
	}
}

// --import --resolved: the data as an import left it accepted, on a
// target only: refused without a mark, with another service's or a
// sync's, and without --yes away from a terminal (its text naming what
// starts); with it, what the record holds starts, the imported service
// included, and only then do the mark and the record go. One whose
// start fails keeps both, and a second one works.
//
// A custom import, complete or resolved, leaves the history of what ran
// on its data and its hold as they were: the dump is loaded by the image
// that runs, so the data stays what that image made it.
func TestImportResolved(t *testing.T) {
	t.Parallel()
	s := newImportSetup(t)
	current := filepath.Join(s.base, "current")
	write(t, releaseFile(t, current, images.ListFile), "mariadb:11.8\tsha256:twelve\tdb\tpulled\tmariadb@sha256:twelve\t\t\t12.1\t12.1\tmariadb:11.8\tsha256:own\t\tmariadb@sha256:own\t11.8\t11.8\n", 0o644)
	held := "services:\n  \"db\":\n    image: \"mariadb@sha256:twelve\"\n    labels:\n      \"devopsy.digest\": \"mariadb@sha256:twelve\"\n      \"devopsy.held\": \"2\"\n"
	write(t, releaseFile(t, current, images.ComposeFile), held, 0o644)
	history := "1\tdb\tran\tmariadb:11.8\tsha256:own\tmariadb@sha256:own\t11.8\t11.8\n2\tdb\tran\tmariadb:12.1\tsha256:twelve\tmariadb@sha256:twelve\t12.1\t12.1\n"
	write(t, filepath.Join(s.base, images.HistoryFile), history, 0o644)
	kept := func(what string) {
		t.Helper()
		if h := readString(filepath.Join(s.base, images.HistoryFile)); h != history {
			t.Errorf("%s: the history changed:\n%s", what, h)
		}
		if c := readString(releaseFile(t, current, images.ComposeFile)); c != held {
			t.Errorf("%s: the hold changed:\n%s", what, c)
		}
	}
	if _, out, code := s.runIO(s.env, []byte("rows\n"), "@prod", "--import", "db", "--yes"); code != 0 {
		t.Fatalf("a complete import (%d):\n%s", code, out)
	}
	kept("a complete custom import")
	if _, out, code := s.runIO(nil, nil, "@prod", "--import", "db", "--resolved", "--yes"); code == 0 || !strings.Contains(out, "no import of db to resolve on @prod") {
		t.Errorf("without a mark (%d):\n%s", code, out)
	}
	if _, out, code := s.runIO(nil, nil, "--import", "db", "--resolved"); code != cli.UsageCode || !strings.Contains(out, "--resolved works on a target only") {
		t.Errorf("locally (%d):\n%s", code, out)
	}
	if _, out, code := s.runIO(append(s.env, "FAKE_FAIL_IMPORT=1"), []byte("rows\n"), "@prod", "--import", "db", "--yes"); code == 0 || !s.mark().IsImport() {
		t.Fatalf("a failing import (%d):\n%s", code, out)
	}
	if _, out, code := s.runIO(nil, nil, "@prod", "--import", "app", "--resolved", "--yes"); code == 0 || !strings.Contains(out, "is db's, not app's: nothing resolved") || !strings.Contains(out, "--import db --resolved") {
		t.Errorf("another service (%d):\n%s", code, out)
	}
	if _, out, code := s.runIO(nil, nil, "@prod", "--import", "db", "--resolved"); code == 0 || !strings.Contains(out, "nothing resolved: no terminal to confirm it on") || !strings.Contains(out, "the import of db into shop/prod did not complete; db was left stopped with app and worker: this starts them on the data the import left") {
		t.Errorf("without --yes (%d):\n%s", code, out)
	}
	s.logs()
	if _, out, code := s.runIO([]string{"FAIL_START=shop-prod"}, nil, "@prod", "--import", "db", "--resolved", "--yes"); code == 0 || !s.mark().IsImport() || s.record() == "" || !strings.Contains(out, "the mark stays") {
		t.Errorf("a start that fails (%d):\n%s", code, out)
	}
	// What the import's extraction a killed devopsy left goes first, this
	// environment's only.
	write(t, s.log+".shop-prod", "FAKE_DB=stream\nFAKE_APP=mnt+import\nFAKE_WORKER=none\nFAKE_LEFT='devopsy-import-shop-prod-123-extract-0:shop-prod:import devopsy-import-shop-prod-eu-9-extract-0:shop-prod-eu:import'\n", 0o644)
	_, out, code := s.runIO(nil, nil, "@prod", "--import", "db", "--resolved", "--yes")
	docker, _ := s.logs()
	if code != 0 || s.mark() != nil || fileExists(filepath.Join(s.base, syncState)) || !strings.Contains(docker, " start app db worker\n") || len(s.stopped()) > 0 {
		t.Errorf("resolved (%d), mark %+v, stopped %v:\n%s\n%s", code, s.mark(), s.stopped(), out, docker)
	}
	kept("a custom import resolved")
	if !strings.Contains(docker, "rm -f devopsy-import-shop-prod-123-extract-0\n") || strings.Contains(docker, "shop-prod-eu-9") {
		t.Errorf("resolved: the import's leftover containers:\n%s", docker)
	}
	write(t, s.log+".shop-prod", "FAKE_DB=stream\nFAKE_APP=mnt+import\nFAKE_WORKER=none\n", 0o644)
	// A sync's mark: only a sync.
	write(t, filepath.Join(s.base, remote.SyncIncompleteFile), remote.IncompleteLine("2026-10-22 10:00:00", "vm1:live", remote.IncompleteCopy, "the copy was cut", ""), 0o644)
	if _, out, code := s.runIO(nil, nil, "@prod", "--import", "db", "--resolved", "--yes"); code == 0 || !strings.Contains(out, "only a sync completes it: nothing resolved") || !strings.Contains(out, "--sync") {
		t.Errorf("a sync's mark (%d):\n%s", code, out)
	}
	if _, out, code := s.runIO(s.env, []byte("rows\n"), "@prod", "--import", "db", "--yes"); code == 0 || !strings.Contains(out, "only a sync completes it: nothing imported") || fileExists(filepath.Join(s.base, syncState)) {
		t.Errorf("an import over a sync's mark (%d):\n%s", code, out)
	}
	if m := s.mark(); m == nil || m.Code != remote.IncompleteCopy {
		t.Errorf("an import removed a sync's mark: %+v", m)
	}
	// An import's mark with the files of a sync's holder killed before it
	// decided (a sync into the marked environment, cut): the data is partly
	// a sync's, which only a sync completes. An import settles them first
	// and refuses; --resolved must not clear the import's mark and start
	// everything over them, with --status then saying a sync was cut and
	// nothing runs on it.
	write(t, filepath.Join(s.base, remote.SyncIncompleteFile), remote.IncompleteLine("2026-10-22 10:00:00", "db", remote.IncompleteImport, "it failed or was cut after its first write: its data may be partial", ""), 0o644)
	write(t, filepath.Join(s.base, syncState), "stop app import.1\n", 0o644)
	write(t, filepath.Join(s.base, remote.SyncStartedFile), "devopsy@one:live 1.2\nwriter import db 999 running\n", 0o644)
	s.logs()
	_, out, code = s.runIO(nil, nil, "@prod", "--import", "db", "--resolved", "--yes")
	docker, _ = s.logs()
	if code == 0 || s.mark() == nil || !strings.Contains(out, "--sync") || strings.Contains(docker, " start ") {
		t.Errorf("--resolved over a killed holder's sync files (%d), mark %+v:\n%s\n%s", code, s.mark(), out, docker)
	}
}

// --resolved's prompt names what the record holds, which is what starts:
// a service down before the import (brought up for it, stopped again by
// the failure, never recorded) is not among them, and the prompt must
// not say it was left stopped and starts now.
func TestImportResolvedPromptRecord(t *testing.T) {
	t.Parallel()
	s := newImportSetup(t)
	write(t, s.log+".shop-prod", "FAKE_DB=stream\nFAKE_APP=mnt+import\nFAKE_WORKER=none\nFAKE_DB_DOWN=1\n", 0o644)
	if _, out, code := s.runIO(append(s.env, "FAKE_FAIL_IMPORT=1"), []byte("rows\n"), "@prod", "--import", "db", "--yes"); code == 0 || !s.mark().IsImport() || !regexp.MustCompile(`^stop app import\.[0-9]+\nstop worker import\.[0-9]+\n$`).MatchString(s.record()) {
		t.Fatalf("a failing import of a db down before (%d), record %q:\n%s", code, s.record(), out)
	}
	_, out, code := s.runIO(nil, nil, "@prod", "--import", "db", "--resolved")
	if code == 0 || !strings.Contains(out, "nothing resolved: no terminal to confirm it on") {
		t.Fatalf("without --yes (%d):\n%s", code, out)
	}
	if strings.Contains(out, "db was left stopped") || !strings.Contains(out, "app and worker") {
		t.Errorf("the prompt claims db was left stopped and starts, but the record holds app and worker only:\n%s", out)
	}
}

// An import whose session ends while its script waits for the release
// lock (Ctrl-C, a drop) changes nothing once the lock comes: like the
// upload's, what the session sent is not acted on (nothing stopped, no
// bounce of the import set), after devopsy said nothing was imported.
func TestImportCutWhileWaitingForLock(t *testing.T) {
	t.Parallel()
	s := newImportSetup(t)
	// A release lock held by another session: flock -n 9 fails and the
	// wait lasts until the busy file goes.
	busy := filepath.Join(s.tmp, "busy")
	write(t, busy, "", 0o644)
	s.fake("flock", "#!/bin/sh\n"+testfile.Waits+"echo \"flock $*\" >> \"$DOCKER_LOG\"\nif [ -e \"$FAKE_LOCK_BUSY\" ]; then\n  case \"$*\" in\n    '-n 9') exit 1 ;;\n    '-w 600 9') waitGone \"$FAKE_LOCK_BUSY\" ;;\n  esac\nfi\nexit 0\n")
	cmd, errs := s.start([]string{"FAKE_LOCK_BUSY=" + busy}, []byte("rows\n"), "@prod", "--import", "db", "--yes")
	for start := time.Now(); !strings.Contains(errs.String(), "waiting for the release running on"); time.Sleep(50 * time.Millisecond) {
		if time.Since(start) > startWait {
			t.Fatalf("the import never waited for the lock:\n%s", errs)
		}
	}
	_ = cmd.Process.Signal(syscall.SIGINT)
	for start := time.Now(); !strings.Contains(errs.String(), "interrupted: nothing imported into @prod"); time.Sleep(50 * time.Millisecond) {
		if time.Since(start) > 10*time.Second {
			t.Fatalf("the interrupt was not taken:\n%s", errs)
		}
	}
	s.logs()
	os.Remove(busy)
	_ = s.wait(cmd, errs, "the interrupted import")
	docker, _ := s.logs()
	if fileExists(s.imported) || s.mark() != nil || strings.Contains(docker, " stop ") || strings.Contains(docker, " up -d ") || strings.Contains(docker, " start ") {
		t.Errorf("after the lock came, the cut import acted on what the session had sent (imported %v, mark %+v):\n%s\n%s", fileExists(s.imported), s.mark(), errs, docker)
	}
}

// A service kept down that Docker would start again on its own (restart:
// always) is said: a reboot would run it on the partial data.
func TestImportRestartAlways(t *testing.T) {
	t.Parallel()
	s := newImportSetup(t)
	write(t, s.log+".shop-prod", "FAKE_DB=stream\nFAKE_APP=mnt+import\nFAKE_DB_RESTART=always\n", 0o644)
	if _, out, code := s.runIO(append(s.env, "FAKE_FAIL_IMPORT=1"), []byte("rows\n"), "@prod", "--import", "db", "--yes"); code == 0 || !strings.Contains(out, "devopsy: warning: db has restart: always: Docker starts it again when its daemon starts (a reboot), on the data as it is") || strings.Contains(out, "app has restart") {
		t.Errorf("restart: always (%d):\n%s", code, out)
	}
}

// What a prompt that replaces or removes an environment's data asks to
// type: its full name, with the instance in a project that has them, said
// as its path.
func TestEnvWord(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ config, address, want string }{
		{"project: whoami\nenvironments:\n  prod: {}\n", "vm1:prod", "whoami/prod"},
		{"project: shop\ninstances: true\nenvironments:\n  prod: {}\n", "vm1:eu/prod", "shop/eu/prod"},
	} {
		dir := t.TempDir()
		write(t, filepath.Join(dir, ".devopsy", "config.yaml"), c.config, 0o644)
		write(t, filepath.Join(dir, ".devopsy", "compose.yaml"), "services: {}\n", 0o644)
		tg, err := remote.LoadTarget(filepath.Join(dir, ".devopsy"), c.address, func(string) (string, bool) { return "", false })
		if err != nil {
			t.Fatal(err)
		}
		if got := envWord(tg); got != (typed{"this environment's path", c.want}) {
			t.Errorf("%s: %q, want %q", c.address, got, c.want)
		}
	}
}

// A sync into a child whose import did not complete: refused before the
// parent stops anything when the parent does not copy that service (only
// a sync that writes it may clear the mark); one that copies it clears
// the mark and starts what the import kept down, the child's prepare
// ending what the import left first (its containers). A sync cut over it
// leaves the sync's mark, which only a sync clears: an import and
// --resolved refuse, naming --sync.
func TestSyncOverImportMark(t *testing.T) {
	t.Parallel()
	s := newImportSetup(t)
	write(t, s.log+".shop-prod", "FAKE_DB=stream\nFAKE_APP=mnt+import\n", 0o644)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	dev := filepath.Join(s.root, "shop", "dev")
	devMark := func() *remote.Incomplete { return readMark(dev) }
	write(t, s.log+".shop-dev", "FAKE_DB=stream\nFAKE_APP=mnt+import\n", 0o644)
	if _, out, code := s.runIO(append(s.env, "FAKE_FAIL_IMPORT=1"), []byte("rows\n"), "@dev", "--import", "db", "--yes"); code == 0 || !devMark().IsImport() {
		t.Fatalf("a failing import into dev (%d):\n%s", code, out)
	}
	// On a child, a sync is a way out too.
	if out, _ := s.run(nil, "@dev", "--status"); !strings.Contains(out, "devopsy @dev --sync") {
		t.Errorf("--status of an import-marked child:\n%s", out)
	}
	s.logs()
	write(t, s.log+".shop-prod", "FAKE_DB=none\nFAKE_APP=mnt+import\n", 0o644)
	out, code := s.run(s.env, "@dev", "--sync", "--yes")
	docker, _ := s.logs()
	if code == 0 || !strings.Contains(out, "the import of db into the child did not complete, and the parent does not copy db: a sync completes it only by copying it: nothing changed") || strings.Contains(docker, "shop-prod compose -f "+filepath.Join(s.root, "shop", "prod", "current", ".devopsy", "compose.yaml")+" stop") || !devMark().IsImport() {
		t.Errorf("a parent not copying db (%d):\n%s\n%s", code, out, docker)
	}
	write(t, s.log+".shop-prod", "FAKE_DB=stream\nFAKE_APP=mnt+import\n", 0o644)
	write(t, s.log+".shop-dev", "FAKE_DB=stream\nFAKE_APP=mnt+import\nFAKE_LEFT='devopsy-import-shop-dev-77:shop-dev:import devopsy-import-shop-dev-eu-77:shop-dev-eu:import'\n", 0o644)
	out, code = s.run(s.env, "@dev", "--sync", "--yes")
	docker, _ = s.logs()
	stopped := strings.Fields(readString(s.log + ".stopped.shop-dev"))
	if code != 0 || devMark() != nil || fileExists(filepath.Join(dev, syncState)) || slices.Contains(stopped, "app") || slices.Contains(stopped, "db") || !strings.Contains(docker, "rm -f devopsy-import-shop-dev-77\n") || strings.Contains(docker, "shop-dev-eu-77") {
		t.Errorf("a sync copying db (%d), mark %+v, stopped %v:\n%s\n%s", code, devMark(), stopped, out, docker)
	}

	// Marked again, then a sync cut after it wrote: the sync's mark.
	if _, out, code := s.runIO(append(s.env, "FAKE_FAIL_IMPORT=1"), []byte("rows\n"), "@dev", "--import", "db", "--yes"); code == 0 || !devMark().IsImport() {
		t.Fatalf("a failing import into dev (%d):\n%s", code, out)
	}
	if out, code := s.run(append(s.env, "FAIL_RSYNC=23"), "@dev", "--sync", "--yes"); code == 0 || devMark() == nil || devMark().Code != remote.IncompleteCopy {
		t.Fatalf("a cut sync over an import's mark (%d), mark %+v:\n%s", code, devMark(), out)
	}
	if _, out, code := s.runIO(s.env, []byte("rows\n"), "@dev", "--import", "db", "--yes"); code == 0 || !strings.Contains(out, "only a sync completes it: nothing imported") {
		t.Errorf("an import over the sync's mark (%d):\n%s", code, out)
	}
	if _, out, code := s.runIO(nil, nil, "@dev", "--import", "db", "--resolved", "--yes"); code == 0 || !strings.Contains(out, "--sync") {
		t.Errorf("--resolved over the sync's mark (%d):\n%s", code, out)
	}
}

// A sync over an import's mark that writes nothing (refused: the parent
// does not copy the service) leaves what the import stopped down, and
// only that: the push says nothing changed, so a service the sync's own
// prepare stopped, whose data the import never touched (db, own), runs
// again, as it did before the sync.
func TestSyncRefusedOverImportMark(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	dev := filepath.Join(s.root, "shop", "dev")
	write(t, s.log+".shop-dev", "FAKE_APP=mnt+import\n", 0o644)
	if _, errs, code := s.runIO([]string{"FAIL_TAR=1"}, tarOf(t, map[string]string{"storage/f": "x\n"}), "@dev", "--import", "app", "--yes"); code == 0 || readMark(dev) == nil || readMark(dev).From != "app" {
		t.Fatalf("a failing import of app into dev (%d), mark %+v:\n%s", code, readMark(dev), errs)
	}
	if stopped := strings.Fields(readString(s.log + ".stopped.shop-dev")); slices.Contains(stopped, "db") || !slices.Contains(stopped, "app") {
		t.Fatalf("after the import: stopped %v", stopped)
	}
	write(t, s.log+".shop-prod", "FAKE_APP=none\n", 0o644)
	out, code := s.run(nil, "@dev", "--sync", "--yes")
	stopped := strings.Fields(readString(s.log + ".stopped.shop-dev"))
	if code == 0 || !strings.Contains(out, "the parent does not copy app") || !readMark(dev).IsImport() || slices.Contains(stopped, "db") || !slices.Contains(stopped, "app") {
		t.Errorf("a refused sync over app's import mark (%d), stopped %v:\n%s", code, stopped, out)
	}

	// A sync whose child prepare fails (its hook refuses, before it stops
	// anything) writes nothing either: what the import stopped stays
	// down, as the mark says.
	hook := filepath.Join(dev, "current", ".devopsy", "capabilities", "data", "prepare")
	write(t, hook, "#!/bin/sh\n[ \"$1\" != child ] || { echo 'prepare child refuses'; exit 3; }\n", 0o755)
	out, code = s.run(nil, "@dev", "--sync", "--yes")
	stopped = strings.Fields(readString(s.log + ".stopped.shop-dev"))
	if code == 0 || !strings.Contains(out, "prepare child refuses") || !readMark(dev).IsImport() || !slices.Contains(stopped, "app") {
		t.Errorf("a sync whose prepare failed over app's import mark (%d), stopped %v:\n%s", code, stopped, out)
	}
	os.Remove(hook)

	// The parent copies app, but not all of it: the child's app mounts
	// cache too, which the parent lacks, so what the import half wrote
	// there would stay. Refused, naming it; with it, the sync clears the
	// mark.
	prodMnt := filepath.Join(s.root, "shop", "prod", "shared", "mnt")
	write(t, filepath.Join(prodMnt, "storage", "f"), "prod\n", 0o644)
	write(t, s.log+".shop-prod", "FAKE_APP=mnt+import\n", 0o644)
	write(t, s.log+".shop-dev", "FAKE_APP=mnt+import\nFAKE_APP_MOUNT2=/cache\n", 0o644)
	out, code = s.run(nil, "@dev", "--sync", "--yes")
	if code == 0 || !strings.Contains(out, "the parent does not copy ./mnt/cache, which the child's app mounts: a sync completes it only by copying all of it: nothing changed") || !readMark(dev).IsImport() {
		t.Errorf("a sync copying part of app (%d):\n%s", code, out)
	}
	// The case --reset is the way out of (a half-written entry the
	// parent lacks): the refusal on the marked child says so, as every
	// refusal on a marked child does (remote.ResetFix).
	if !strings.Contains(out, "$ devopsy @dev --reset") {
		t.Errorf("the refusal of a sync copying part of app does not offer --reset:\n%s", out)
	}
	write(t, filepath.Join(prodMnt, "cache", "c"), "prod\n", 0o644)
	write(t, s.log+".shop-prod", "FAKE_APP=mnt+import\nFAKE_APP_MOUNT2=/cache\n", 0o644)
	if out, code := s.run(nil, "@dev", "--sync", "--yes"); code != 0 || readMark(dev) != nil {
		t.Errorf("a sync copying all of app (%d), mark %+v:\n%s", code, readMark(dev), out)
	}
}

// The data labels are a feature: a server's devopsy without it reads them
// as no label, so what reads them refuses before anything changes, with
// the upgrade line (an export, a sync: the parent's check, before the
// child stops anything; a child's release that syncs, before its
// upload), and nothing else does (a release that does not sync). So do
// --reset's and restores' marks' features.
func TestDataFeaturesRefuseFirst(t *testing.T) {
	t.Parallel()
	s := newImportSetup(t)
	write(t, filepath.Join(s.dot, "config.yaml"), "project: shop\ndefaults:\n  mode: image\n  release: deploy\nenvironments:\n  prod: {}\n  dev: {parent: prod}\n  fresh: {parent: prod}\n", 0o644)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	old := filepath.Join(s.tmp, "old")
	write(t, filepath.Join(old, "devopsy"), "#!/bin/sh\nif [ \"$1\" = --release-settings ]; then "+binary+" --release-settings | sed 's/ "+remote.DataCopyFeature+" / /'; exit; fi\nexec "+binary+" \"$@\"\n", 0o755)
	var env []string
	for _, kv := range s.syncSetup.env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			kv = "PATH=" + old + ":" + v
		}
		env = append(env, kv)
	}
	run := func(args ...string) (string, int) {
		cmd := exec.Command(binary, args...)
		cmd.Dir = s.project
		cmd.Env = append(env, s.env...)
		cmd.Stdin = strings.NewReader("")
		out, _ := cmd.CombinedOutput()
		return string(out), cmd.ProcessState.ExitCode()
	}
	lacks := "the server's devopsy lacks what this needs (" + remote.DataCopyFeature
	s.logs()
	for _, args := range [][]string{{"@prod", "--export", "db"}, {"@dev", "--sync", "--yes"}, {"@fresh", "--release"}} {
		out, code := run(args...)
		docker, _ := s.logs()
		if code == 0 || !strings.Contains(out, lacks) || !strings.Contains(out, "--upgrade") || strings.Contains(docker, " stop ") {
			t.Errorf("%v (%d):\n%s\n%s", args, code, out, docker)
		}
	}
	if fileExists(filepath.Join(s.root, "shop", "fresh", "releases")) {
		t.Errorf("a child's first release uploaded")
	}
	if out, code := run("@dev", "--release-no-sync"); code != 0 || strings.Contains(out, "lacks") {
		t.Errorf("a release that does not sync (%d):\n%s", code, out)
	}
	// One lacking only --reset's feature: a reset refuses before anything
	// stops (an older parent would sync without wiping), a sync goes on.
	write(t, filepath.Join(old, "devopsy"), "#!/bin/sh\nif [ \"$1\" = --release-settings ]; then "+binary+" --release-settings | sed 's/ "+remote.ResetFeature+" / /'; exit; fi\nexec "+binary+" \"$@\"\n", 0o755)
	s.logs()
	out, code := run("@dev", "--reset", "--yes")
	docker, _ := s.logs()
	if code == 0 || !strings.Contains(out, "the server's devopsy lacks what this needs ("+remote.ResetFeature) || strings.Contains(docker, " stop ") || strings.Contains(docker, " down ") {
		t.Errorf("a reset on a server without it (%d):\n%s\n%s", code, out, docker)
	}
	if out, _ := run("@dev", "--sync", "--yes"); strings.Contains(out, "lacks") || !strings.Contains(out, "copying @devopsy@one:prod") {
		t.Errorf("a sync on a server without reset:\n%s", out)
	}
	// One lacking restores' marks: every sync refuses before anything
	// stops, whether or not the child has one (a parent that cannot read
	// it would clear it over what it does not copy).
	write(t, filepath.Join(old, "devopsy"), "#!/bin/sh\nif [ \"$1\" = --release-settings ]; then "+binary+" --release-settings | sed 's/ "+restoreMarkNeed+" / /'; exit; fi\nexec "+binary+" \"$@\"\n", 0o755)
	s.logs()
	out, code = run("@dev", "--sync", "--yes")
	docker, _ = s.logs()
	if code == 0 || !strings.Contains(out, "the server's devopsy lacks what this needs (") || !strings.Contains(out, restoreMarkNeed+")") || strings.Contains(docker, " stop ") {
		t.Errorf("a sync from a parent without restores' marks (%d):\n%s\n%s", code, out, docker)
	}
}

// A child's first release creates, before its finish hook, the services
// with data and the child side's set by labels: an import app without
// data, and a worker without labels that depends on an own database (up
// creates dependencies, never dependents).
func TestSyncFirstReleaseCreatesSet(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, filepath.Join(s.dot, "config.yaml"), "project: shop\ndefaults:\n  mode: image\n  release: deploy\nenvironments:\n  prod: {}\n  dev: {parent: prod}\n", 0o644)
	write(t, filepath.Join(s.dot, "capabilities", "data", "finish"), "#!/bin/sh\necho \"finish $1 $2\"\n", 0o755)
	s.releaseProd(nil)
	s.labels("FAKE_APP=-+import\nFAKE_DB=mnt+own\nFAKE_WORKER=none")
	defer s.labels("")
	write(t, s.log+".shop-dev", "FAKE_APP=-+import\nFAKE_DB=mnt+own\nFAKE_WORKER=none\nFAKE_ABSENT='app db worker'\n", 0o644)
	out, code := s.run(nil, "@dev", "--release")
	docker, _ := s.logs()
	if code != 0 || !strings.Contains(out, "devopsy: creating app, db and worker") || strings.Index(out, "devopsy: creating app, db and worker") > strings.Index(out, "finish child go") || !strings.Contains(docker, " up -d --wait app db worker\n") {
		t.Errorf("first release (%d):\n%s\n%s", code, out, docker)
	}

	// A worker in a profile that is not up (COMPOSE_PROFILES unset): an
	// up naming it starts it all the same, so it is not created, as the
	// run step's up would not: stops leave such a service as it is too.
	write(t, filepath.Join(s.dot, "config.yaml"), "project: shop\ndefaults:\n  mode: image\n  release: deploy\nenvironments:\n  prod: {}\n  dev: {parent: prod}\n  fresh: {parent: prod}\n", 0o644)
	write(t, s.log+".shop-fresh", "FAKE_APP=-+import\nFAKE_DB=mnt+own\nFAKE_WORKER=none\nFAKE_WORKER_PROFILE=tools\nFAKE_ABSENT='app db worker'\n", 0o644)
	out, code = s.run(nil, "@fresh", "--release")
	docker, _ = s.logs()
	if code != 0 || !strings.Contains(out, "devopsy: creating app and db\n") || !strings.Contains(docker, " up -d --wait app db\n") {
		t.Errorf("first release, worker in an inactive profile (%d):\n%s\n%s", code, out, docker)
	}

	// With its profile up it is created; streamed in an inactive one, it
	// is up for its import only.
	write(t, filepath.Join(s.dot, "config.yaml"), "project: shop\ndefaults:\n  mode: image\n  release: deploy\nenvironments:\n  prod: {}\n  dev: {parent: prod}\n  on: {parent: prod}\n  streamed: {parent: prod}\n", 0o644)
	write(t, s.log+".shop-on", "FAKE_APP=-+import\nFAKE_DB=mnt+own\nFAKE_WORKER=none\nFAKE_WORKER_PROFILE=tools\nFAKE_ABSENT='app db worker'\n", 0o644)
	out, code = s.run([]string{"COMPOSE_PROFILES=web,tools"}, "@on", "--release")
	if code != 0 || !strings.Contains(out, "devopsy: creating app, db and worker\n") {
		t.Errorf("first release, worker in an active profile (%d):\n%s", code, out)
	}
	s.labels("FAKE_APP=-+import\nFAKE_DB=mnt\nFAKE_WORKER=stream")
	write(t, filepath.Join(s.root, "shop", "prod", "current", ".devopsy", "capabilities", "data", "export"), "#!/bin/sh\necho dump\n", 0o755)
	write(t, filepath.Join(s.dot, "capabilities", "data", "import"), "#!/bin/sh\ncat >/dev/null\n", 0o755)
	write(t, s.log+".shop-streamed", "FAKE_APP=-+import\nFAKE_DB=mnt\nFAKE_WORKER=stream\nFAKE_WORKER_PROFILE=tools\nFAKE_ABSENT='app db worker'\n", 0o644)
	out, code = s.run(nil, "@streamed", "--release")
	if code != 0 || !strings.Contains(out, "devopsy: creating app and db\n") || !strings.Contains(out, "stopping worker again") {
		t.Errorf("first release, a stream worker in an inactive profile (%d):\n%s", code, out)
	}
}

// The hooks' DEVOPSY_DATA_STOP is what the operation stops on their side
// (by labels, at prepare and finish go), and at finish child partial what
// the record says is down; settle with labels it cannot read (a release
// from before them) warns and goes on, with what the record says.
func TestDataStopEnv(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	caps := filepath.Join(s.dot, "capabilities", "data")
	write(t, filepath.Join(caps, "prepare"), "#!/bin/sh\necho \"prepare $1 stop=$DEVOPSY_DATA_STOP\"\n", 0o755)
	write(t, filepath.Join(caps, "finish"), "#!/bin/sh\necho \"finish $1 $2 stop=$DEVOPSY_DATA_STOP\"\n", 0o755)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	s.labels("FAKE_APP=mnt+import\nFAKE_DB=mnt")
	defer s.labels("")
	out, code := s.run(nil, "@dev", "--sync", "--yes")
	for _, want := range []string{"prepare child stop=app\n", "prepare parent stop=\n", "finish parent go stop=\n", "finish child go stop=app\n"} {
		if code != 0 || !strings.Contains(out, want) {
			t.Errorf("missing %q (%d):\n%s", want, code, out)
		}
	}
	out, code = s.run([]string{"FAIL_RSYNC=23"}, "@dev", "--sync", "--yes")
	if code == 0 || !strings.Contains(out, "finish child partial stop=app\n") {
		t.Errorf("a cut sync (%d):\n%s", code, out)
	}
	// A killed holder's record, labels it cannot read: settled all the
	// same.
	dev := filepath.Join(s.root, "shop", "dev")
	write(t, filepath.Join(dev, remote.SyncStartedFile), "devopsy@one:prod 1.2\n", 0o644)
	write(t, s.log+".shop-dev", "FAKE_APP=pause\n", 0o644)
	cmd := exec.Command(binary, "--sync-services", "settle")
	cmd.Dir = filepath.Join(dev, "current")
	cmd.Env = append(append([]string{}, s.env...), "COMPOSE_PROJECT_NAME=shop-dev", "PWD="+cmd.Dir)
	settled, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(settled), "devopsy: warning: settling with the record alone: service app: devopsy.data=pause") || !strings.Contains(string(settled), "finish child partial stop=app") || fileExists(filepath.Join(dev, remote.SyncStartedFile)) {
		t.Errorf("settle with labels it cannot read (%v):\n%s", err, settled)
	}
}

// A local Ctrl-C while what was stopped starts again: the terminal's
// signal reaches devopsy's group, never the restore's compose, and
// everything comes back.
func TestRestoreSurvivesCtrlC(t *testing.T) {
	t.Parallel()
	s := newImportSetup(t)
	start := filepath.Join(s.tmp, "start")
	write(t, filepath.Join(s.dot, "mnt", "db", "x"), "x\n", 0o644)
	cmd := exec.Command(binary, "--export", "db")
	cmd.Dir = s.project
	cmd.Env = append(append([]string{}, s.syncSetup.env...), "FAKE_DB=mnt+own", "FAKE_START_WAIT="+start)
	var errs bytes.Buffer
	cmd.Stdout, cmd.Stderr = io.Discard, &errs
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitFile(t, start, "the restore's start", startWait, errs.String)
	// As a terminal does: the whole foreground group.
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGINT)
	time.Sleep(300 * time.Millisecond)
	write(t, start+".go", "", 0o644)
	_ = cmd.Wait()
	if stopped := strings.Fields(readString(s.log + ".stopped.shop")); len(stopped) > 0 {
		t.Errorf("left down after a Ctrl-C during the restore: %v\n%s", stopped, errs.String())
	}
}

// --reset starts a child over from its parent: everything a sync checks
// first, then at the copy's first write every container and volume goes
// and mnt is emptied (entries the labels do not copy included), the copy
// goes in as on a first release, the services with data are created and
// the run step runs; any mark goes once it completes, and the services
// a failing start left unmade are made by the next lock-taker. A parent that
// refuses, or has nothing to copy, wipes nothing; an environment without
// a parent, and no terminal without --yes, refuse.
func TestSyncReset(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	dev := filepath.Join(s.root, "shop", "dev")
	write(t, filepath.Join(s.mnt("dev"), "storage", "old.txt"), "dev\n", 0o644)
	write(t, filepath.Join(s.mnt("dev"), "logs", "access.log"), "dev\n", 0o644)
	kept := func() bool { return fileExists(filepath.Join(s.mnt("dev"), "logs", "access.log")) }
	if out, code := s.run(nil, "@prod", "--reset", "--yes"); code == 0 || !strings.Contains(out, "is not a child") {
		t.Errorf("a reset of an environment without a parent (%d):\n%s", code, out)
	}
	if out, code := s.run(nil, "@dev", "--reset"); code == 0 || !strings.Contains(out, "nothing reset") || !strings.Contains(out, "throws away all of @dev's data") || !strings.Contains(out, "data no copy carries included") || !kept() {
		t.Errorf("a reset without --yes away from a terminal (%d):\n%s", code, out)
	}
	// The child's db a stream the parent copies raw: refused by the push
	// before its first write, nothing wiped.
	write(t, s.log+".shop-dev", "FAKE_DB=stream\n", 0o644)
	s.logs()
	out, code := s.run(nil, "@dev", "--reset", "--yes")
	docker, _ := s.logs()
	if code == 0 || strings.Contains(docker, " down ") || !kept() {
		t.Errorf("a reset the parent refuses (%d):\n%s\n%s", code, out, docker)
	}
	write(t, s.log+".shop-prod", "FAKE_APP=none\nFAKE_DB=none\n", 0o644)
	os.Remove(s.log + ".shop-dev")
	out, code = s.run(nil, "@dev", "--reset", "--yes")
	docker, _ = s.logs()
	if code == 0 || !strings.Contains(out, "the parent has no data to start the child over from") || strings.Contains(docker, " down ") || !kept() {
		t.Errorf("a reset from a parent without data (%d):\n%s\n%s", code, out, docker)
	}
	os.Remove(s.log + ".shop-prod")

	// Over an import's mark, which it clears.
	if _, errs, code := s.runIO([]string{"FAIL_TAR=1"}, tarOf(t, map[string]string{"storage/f": "x\n"}), "@dev", "--import", "app", "--yes"); code == 0 || !readMark(dev).IsImport() {
		t.Fatalf("a failing import into dev (%d):\n%s", code, errs)
	}
	s.logs()
	out, code = s.run(nil, "@dev", "--reset", "--yes")
	docker, _ = s.logs()
	if code != 0 || readMark(dev) != nil || fileExists(filepath.Join(dev, syncState)) || !strings.Contains(docker, "shop-dev compose -p shop-dev down --volumes --remove-orphans\n") || !strings.Contains(docker, " up -d --wait app db\n") || !strings.Contains(out, "deploy in shop-dev") || !strings.Contains(out, "devopsy: resetting @dev: every container and volume goes and mnt is emptied; its shared/.env stays\n") {
		t.Errorf("a reset (%d), mark %+v:\n%s\n%s", code, readMark(dev), out, docker)
	}
	if kept() || fileExists(filepath.Join(s.mnt("dev"), "storage", "old.txt")) || readString(filepath.Join(s.mnt("dev"), "storage", "file.txt")) != "from prod\n" || readString(filepath.Join(s.mnt("dev"), "db", "ibdata")) != "rows\n" {
		t.Errorf("after the reset, dev's mnt is not prod's:\n%s", out)
	}
	// The wipe's emptying of mnt is the sync's own write: its container
	// is named by the sync's id, as its rsync's are, so a holder that
	// decides while it runs (the session cut mid-wipe) ends it
	// (endWriters), and it never deletes what a later sync copies.
	for _, l := range strings.Split(docker, "\n") {
		if strings.Contains(l, " find /mnt -mindepth 1 -delete") && !strings.Contains(l, "--name devopsy-sync-") {
			t.Errorf("the wipe empties mnt in a container no holder ends: %s", l)
		}
	}

	// Without a mark, what an import's extraction a killed devopsy left
	// goes with the wipe (it may still write into mnt), this
	// environment's only.
	write(t, s.log+".shop-dev", "FAKE_LEFT='devopsy-import-shop-dev-42-extract-0:shop-dev:import devopsy-import-shop-dev-1-42-extract-0:shop-dev-1:import'\n", 0o644)
	out, code = s.run(nil, "@dev", "--reset", "--yes")
	docker, _ = s.logs()
	if code != 0 || !strings.Contains(docker, "rm -f devopsy-import-shop-dev-42-extract-0\n") || strings.Contains(docker, "rm -f devopsy-import-shop-dev-1-42") || strings.Index(docker, "rm -f devopsy-import-shop-dev-42-extract-0") > strings.Index(docker, " down --volumes") {
		t.Errorf("a reset over an import's leftover containers (%d):\n%s\n%s", code, out, docker)
	}
	// Its copy in whole, making its services fails: the record names each it was to make (make
	// lines), which --status says are down, and the next lock-taker makes them (the run step
	// here ups nothing), dropping the lines.
	if out, code := s.run([]string{"FAIL_UP=shop-dev"}, "@dev", "--reset", "--yes"); code == 0 || readMark(dev) != nil || !strings.Contains(readString(filepath.Join(dev, syncState)), "make db\n") {
		t.Fatalf("a reset whose up fails (%d), record %q:\n%s", code, readString(filepath.Join(dev, syncState)), out)
	}
	if out, _ := s.run(nil, "@dev", "--status"); !strings.Contains(out, "an earlier operation did not create ") || !strings.Contains(out, "db") {
		t.Errorf("--status after a reset that could not make its services:\n%s", out)
	}
	s.logs()
	out, code = s.run(nil, "@dev", "--release-no-sync")
	docker, _ = s.logs()
	if left := fakeDown(s, "shop-dev"); code != 0 || len(left) != 0 || fileExists(filepath.Join(dev, syncState)) || !strings.Contains(docker, " up -d --wait ") {
		t.Errorf("the release after it (%d), %v down, record %q:\n%s\n%s", code, left, readString(filepath.Join(dev, syncState)), out, docker)
	}
}

// A reset wipes every entry and volume, so every data service's history
// starts over, the ones the copy writes nothing for included (here db,
// devopsy.data.copy=none): its data is gone, and a later lower label is
// no data's (review: the reset kept db's window, and the release after it
// was refused for data that no longer existed).
func TestSyncResetStartsHistoriesOver(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	env := []string{"FAKE_DB=keep", "FAKE_DB_VERSION=12"}
	s.releaseProd(env)
	if out, code := s.run(env, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	dev := filepath.Join(s.root, "shop", "dev")
	history := filepath.Join(dev, images.HistoryFile)
	write(t, history, "1\tdb\tran\tmariadb:12\tsha256:twelve\tmariadb@sha256:twelve\t12\t12\n", 0o644)
	if out, code := s.run(env, "@dev", "--reset", "--yes"); code != 0 {
		t.Fatalf("the reset (%d):\n%s", code, out)
	}
	if out, code := s.run([]string{"FAKE_DB=keep", "FAKE_DB_VERSION=11"}, "@dev", "--release-no-sync"); code != 0 {
		t.Errorf("a release at 11 after the reset (%d), history:\n%s\n%s", code, readString(history), out)
	}
}

// A reset whose parent has none of the entries its labels name (a prod
// that never wrote its storage) copies nothing, so no write ever claims
// the child: it must not report a reset done with the child's data
// untouched (the help: all of it goes).
func TestSyncResetNothingPresent(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	write(t, filepath.Join(s.mnt("dev"), "storage", "old.txt"), "dev\n", 0o644)
	os.RemoveAll(filepath.Join(s.mnt("prod"), "storage"))
	os.RemoveAll(filepath.Join(s.mnt("prod"), "db"))
	s.logs()
	out, code := s.run(nil, "@dev", "--reset", "--yes")
	docker, _ := s.logs()
	if code == 0 && fileExists(filepath.Join(s.mnt("dev"), "storage", "old.txt")) {
		t.Errorf("a reset that wiped nothing succeeded (%d), down: %v:\n%s\n%s", code, strings.Contains(docker, " down "), out, docker)
	}
}

// An mnt export carries its data's history (a pax global header, before
// the members), and an import on a target checks the environment's
// labels against it before anything stops, as a sync checks its
// parent's: at the data's version it goes on, nothing held, its history
// the export's from an import line; a lower version is refused, nothing
// stopped or written, unless --accept-image, which reaches the server's
// import. Without a target nothing is checked, so --accept-image there
// is an error.
func TestImportExportImages(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	current := filepath.Join(s.root, "shop", "prod", "current")
	base := filepath.Join(s.root, "shop", "prod")
	list := releaseFile(t, current, images.ListFile)
	write(t, list, "mariadb:11.8\tsha256:own\tapp\tpulled\tmariadb@sha256:own\t\t\t11.8\t11.8\n", 0o644)
	write(t, filepath.Join(base, images.HistoryFile), "1\tapp\tran\tmariadb:11.8\tsha256:own\tmariadb@sha256:own\t11.8\t11.8\n", 0o644)
	write(t, filepath.Join(s.mnt("prod"), "storage", "file.txt"), "from prod\n", 0o644)
	env := []string{"FAKE_APP_IMAGE=mariadb:11.8", "FAKE_APP_VERSION=11.8", "FAKE_IMAGES=sha256:own=mariadb@sha256:own"}
	out, errs, code := s.runIO(env, nil, "@prod", "--export", "app")
	if code != 0 {
		t.Fatalf("@prod --export app (%d):\n%s", code, errs)
	}
	h, err := tar.NewReader(bytes.NewReader(out)).Next()
	if err != nil || h.Typeflag != tar.TypeXGlobalHeader || h.PAXRecords[images.ExportKey] != "data\tapp\nran\t1\tapp\tran\tmariadb:11.8\tsha256:own\tmariadb@sha256:own\t11.8\t11.8\n" {
		t.Fatalf("the export's first header (%v): %+v", err, h)
	}
	s.logs()

	// At the data's version: imported, nothing held, its history the
	// export's.
	_, errs, code = s.runIO(env, out, "@prod", "--import", "app", "--yes")
	if code != 0 || readString(filepath.Join(s.mnt("prod"), "storage", "file.txt")) != "from prod\n" {
		t.Fatalf("an import at the data's version (%d):\n%s", code, errs)
	}
	if c := readString(releaseFile(t, current, images.ComposeFile)); heldIn(c, "mariadb:11.8") {
		t.Errorf("held on the export's image:\n%s", c)
	}
	if h := readString(filepath.Join(base, images.HistoryFile)); !strings.Contains(h, "\tapp\t"+images.Imported+"\tmariadb:11.8\tsha256:own\tmariadb@sha256:own\t11.8\t11.8\n") {
		t.Errorf("history:\n%s", h)
	}

	// A lower version here: refused before anything stops.
	write(t, list, "mariadb:11.4\tsha256:four\tapp\tpulled\tmariadb@sha256:four\t\t\t11.4\t11.4\n", 0o644)
	write(t, filepath.Join(s.mnt("prod"), "storage", "file.txt"), "prod's own\n", 0o644)
	env = []string{"FAKE_APP_IMAGE=mariadb:11.4", "FAKE_APP_VERSION=11.4", "FAKE_IMAGES=sha256:own=mariadb@sha256:own sha256:four=mariadb@sha256:four"}
	s.logs()
	_, errs, code = s.runIO(env, out, "@prod", "--import", "app", "--yes")
	docker, _ := s.logs()
	if code == 0 || !strings.Contains(errs, "app: devopsy.data.version=11.4 is lower than the export's data's version, 11.8") || !strings.Contains(errs, "accept it, its data's history starting over from it, the same export on its stdin:") || !strings.Contains(errs, "--import app --accept-image app\n") || strings.Contains(docker, " stop ") || readString(filepath.Join(s.mnt("prod"), "storage", "file.txt")) != "prod's own\n" || readMark(base) != nil {
		t.Fatalf("a lower version (%d):\n%s\n%s", code, errs, docker)
	}
	if _, errs, code := s.runIO(env, out, "@prod", "--import", "app", "--accept-image", "app", "--yes"); code != 0 || !strings.Contains(errs, "accepted (--accept-image)") || readString(filepath.Join(s.mnt("prod"), "storage", "file.txt")) != "from prod\n" {
		t.Fatalf("accepted (%d):\n%s", code, errs)
	}
	if h := readString(filepath.Join(base, images.HistoryFile)); !strings.Contains(h, "\tapp\t"+images.Forced+"\tmariadb:11.4\t") {
		t.Errorf("history after an accepted import:\n%s", h)
	}

	// Without a target: nothing to accept, and the header is no member.
	if _, errs, code := s.runIO(nil, out, "--import", "app", "--accept-image", "app"); code == 0 || !strings.Contains(errs, "--accept-image is for a target") {
		t.Errorf("--accept-image locally (%d):\n%s", code, errs)
	}
	if _, errs, code := s.runIO(nil, out, "--import", "app"); code != 0 || readString(filepath.Join(s.dot, "mnt", "storage", "file.txt")) != "from prod\n" {
		t.Errorf("a local import of it (%d):\n%s", code, errs)
	}
}

// An import of lower-version data into an environment the restart holds
// (app held on 12.1, its release's own 11.8) runs the release's own image
// on it, its hold gone from its compose file and listing: the hold is
// derived from the history, which the import's took over (it ran the held
// image on the imported data before).
func TestImportDropsHold(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	current := filepath.Join(s.root, "shop", "prod", "current")
	base := filepath.Join(s.root, "shop", "prod")
	list := releaseFile(t, current, images.ListFile)
	write(t, list, "shop-prod-app\tsha256:own\tapp\tpulled\tshop-prod-app@sha256:own\t\t\t11.8\tlatest\n", 0o644)
	write(t, filepath.Join(base, images.HistoryFile), "1\tapp\tran\tshop-prod-app\tsha256:own\tshop-prod-app@sha256:own\t11.8\tlatest\n", 0o644)
	write(t, filepath.Join(s.mnt("prod"), "storage", "file.txt"), "at 11.8\n", 0o644)
	env := []string{"FAKE_APP_VERSION=11.8", "FAKE_IMAGES=sha256:own=shop-prod-app@sha256:own sha256:twelve=shop-prod-app@sha256:twelve", "FAKE_NAMES=shop-prod-app=sha256:own"}
	out, errs, code := s.runIO(env, nil, "@prod", "--export", "app")
	if code != 0 {
		t.Fatalf("@prod --export app (%d):\n%s", code, errs)
	}
	// Since: the restart held app on release 2's 12.1 image.
	write(t, list, "shop-prod-app\tsha256:twelve\tapp\tpulled\tshop-prod-app@sha256:twelve\t\t\t12.1\tlatest\tshop-prod-app\tsha256:own\t\tshop-prod-app@sha256:own\t11.8\tlatest\n", 0o644)
	write(t, releaseFile(t, current, images.ComposeFile), "services:\n  \"app\":\n    image: \"shop-prod-app@sha256:twelve\"\n    labels:\n      \"devopsy.digest\": \"shop-prod-app@sha256:twelve\"\n      \"devopsy.held\": \"2\"\n", 0o644)
	write(t, filepath.Join(base, images.HistoryFile), "1\tapp\tran\tshop-prod-app\tsha256:own\tshop-prod-app@sha256:own\t11.8\tlatest\n2\tapp\tran\tshop-prod-app\tsha256:twelve\tshop-prod-app@sha256:twelve\t12.1\tlatest\n", 0o644)
	// Its own name gone and the registry out of reach: the history taken
	// over, the hold not derived, which the failure says and --resolved
	// derives (review: --resolved found the history taken over and
	// derived nothing, the held image starting on the imported data).
	gone := []string{"FAKE_APP_VERSION=11.8", "FAKE_IMAGES=sha256:own=shop-prod-app@sha256:own sha256:twelve=shop-prod-app@sha256:twelve", "FAIL_PULL=1", "FAKE_GONE=shop-prod-app"}
	s.logs()
	_, errs, code = s.runIO(gone, out, "@prod", "--import", "app", "--yes")
	// What ran through the import (devopsy.data.stop never) is stopped and
	// recorded with what the import stopped, as for a failed write: it
	// would go on running the held image on the imported data.
	if failed, _ := s.logs(); !strings.Contains(failed, "stop app") || !strings.Contains(readString(filepath.Join(base, ".devopsy-sync.services")), "stop app") {
		t.Errorf("app after the import's failed take-over:\n%s\n%s", failed, errs)
	}
	if code == 0 || !strings.Contains(errs, "the import of app completed, but what runs on it could not be derived from its history") || !strings.Contains(errs, "--import app --resolved") || readMark(base) == nil || !readMark(base).IsImport() {
		t.Fatalf("the import with its hold not derived (%d):\n%s", code, errs)
	}
	if c := readString(releaseFile(t, current, images.ComposeFile)); !strings.Contains(c, images.HeldLabel) {
		t.Fatalf("setup: the hold went with the pull failing:\n%s", c)
	}
	// --resolved with the registry still out of reach fails, the mark
	// kept and nothing started (review round 4: it warned, started the
	// held image on the imported data and cleared the mark).
	s.logs()
	_, errs, code = s.runIO(gone, nil, "@prod", "--import", "app", "--resolved", "--yes")
	docker, _ := s.logs()
	if code == 0 || readMark(base) == nil || !readMark(base).IsImport() || strings.Contains(docker, " start ") || !strings.Contains(errs, "app's imported data did not land, as what runs on it could not be derived from its history") || !strings.Contains(errs, "--import app --resolved") {
		t.Fatalf("--resolved with its derivation failing (%d), mark %+v:\n%s\n%s", code, readMark(base), errs, docker)
	}
	if c := readString(releaseFile(t, current, images.ComposeFile)); !strings.Contains(c, images.HeldLabel) {
		t.Fatalf("the failed --resolved changed the hold:\n%s", c)
	}
	_, errs, code = s.runIO(env, nil, "@prod", "--import", "app", "--resolved", "--yes")
	if code != 0 || !strings.Contains(errs, "app runs ") || !strings.Contains(errs, "own image again") {
		t.Fatalf("--resolved after the import (%d):\n%s", code, errs)
	}
	if c := readString(releaseFile(t, current, images.ComposeFile)); heldIn(c, "shop-prod-app") || !strings.Contains(c, "shop-prod-app@sha256:own") {
		t.Errorf("still held after the import:\n%s", c)
	}
	if l := readString(list); !strings.Contains(l, "shop-prod-app\tsha256:own\tapp\tpulled\tshop-prod-app@sha256:own") {
		t.Errorf("the listing after the import:\n%s", l)
	}
}

// An import that pulls and bookmarks the export's image and holds its
// service on it changes the server's images, as a sync's img sync-check
// and sync-done do: under the server's image lock, shared, so a removal
// in another environment, which takes it exclusively, never takes the
// image between its pull and its bookmark. A removal holding it: the
// import waits, says so, and touches no image until it is free.
func TestImportExportImagesImageLock(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	current := filepath.Join(s.root, "shop", "prod", "current")
	write(t, releaseFile(t, current, images.ListFile), "mariadb:11.8\tsha256:own\tapp\tpulled\tmariadb@sha256:own\t\t\tany\t11.8\n", 0o644)
	write(t, filepath.Join(s.mnt("prod"), "storage", "file.txt"), "from prod\n", 0o644)
	env := []string{"FAKE_APP_IMAGE=mariadb:11.8", "FAKE_IMAGES=sha256:own=mariadb@sha256:own"}
	out, errs, code := s.runIO(env, nil, "@prod", "--export", "app")
	if code != 0 {
		t.Fatalf("@prod --export app (%d):\n%s", code, errs)
	}
	s.logs()
	lock, err := os.OpenFile(filepath.Join(s.root, remote.ImagesLock), os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	errFile := filepath.Join(t.TempDir(), "stderr")
	cmd := exec.Command(binary, "@prod", "--import", "app", "--yes")
	cmd.Dir = s.project
	cmd.Env = append(append([]string{}, s.env...), env...)
	cmd.Stdin = bytes.NewReader(out)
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
			t.Fatalf("the import never waited for the image lock:\n%s", readString(errFile))
		}
	}
	if docker, _ := s.logs(); strings.Contains(docker, "image inspect --format {{json .}} mariadb") || strings.Contains(docker, " tag ") {
		t.Errorf("the import touched the server's images while a removal held them:\n%s", docker)
	}
	_ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	select {
	case err := <-done:
		if err != nil || readString(filepath.Join(s.mnt("prod"), "storage", "file.txt")) != "from prod\n" {
			t.Errorf("the import, once the lock was free (%v):\n%s", err, readString(errFile))
		}
		if !strings.Contains(readString(errFile), "done waiting for the server's images (") {
			t.Errorf("the import never said how long it waited:\n%s", readString(errFile))
		}
	case <-time.After(20 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("the import never went on once the lock was free:\n%s", readString(errFile))
	}
}

// A pax global header is no member to archive/tar, but GNU tar applies
// its records to every member after it (checked in devopsy.internal/util:5, GNU
// tar 1.35): a path or linkpath there renames members and retargets
// links the checks never saw, storage/b -> a extracted as storage/evil
// -> /etc/shadow. The export's header carries its record alone; a global
// header with anything GNU tar applies, first (beside the export's
// record) or later, is refused before anything changes.
func TestTarGlobalHeaders(t *testing.T) {
	t.Parallel()
	global := func(records map[string]string) *tar.Header {
		return &tar.Header{Typeflag: tar.TypeXGlobalHeader, PAXRecords: records}
	}
	record := "image\tapp\tmariadb:11.8\tsha256:a\tmariadb@sha256:a\n"
	for _, c := range []struct {
		name    string
		members []*tar.Header
	}{
		{"a later global header", []*tar.Header{
			global(map[string]string{images.ExportKey: record}),
			{Name: "storage/", Typeflag: tar.TypeDir, Mode: 0o755},
			global(map[string]string{"linkpath": "/etc/shadow", "path": "storage/evil"}),
			{Name: "storage/b", Typeflag: tar.TypeSymlink, Linkname: "a", Mode: 0o777},
		}},
		{"the export's header with a linkpath", []*tar.Header{
			global(map[string]string{images.ExportKey: record, "linkpath": "/etc/shadow"}),
			{Name: "storage/", Typeflag: tar.TypeDir, Mode: 0o755},
			{Name: "storage/b", Typeflag: tar.TypeSymlink, Linkname: "a", Mode: 0o777},
		}},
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
		if es, err := tarEntries(spool); !errors.Is(err, errOutside) && !errors.Is(err, errMember) {
			t.Errorf("%s: not refused (%v): %v", c.name, err, es)
		}
	}
}

// An import's tar is checked and extracted as one reading: archive/tar checks it and writes
// it again (canonSpool), and GNU tar, which extracts, reads only that copy. Each tar here is one
// the two read differently (a GNU.sparse.size record alone, a long name beside a pax path,
// GNU.sparse.name on a plain member, a GNU header's prefix): the raw spool, a control, lists to
// GNU tar what archive/tar never saw (a block device, a setuid root file, a link at a bind
// source); the copy lists exactly what was checked. GNU tar where there is one (Linux's checks).
func TestImportExtractsWhatWasChecked(t *testing.T) {
	t.Parallel()
	gnu := exec.Command("tar", "--version")
	if out, err := gnu.Output(); err != nil || !strings.Contains(string(out), "GNU tar") {
		t.Skip("no GNU tar")
	}
	list := func(spool string) []string {
		t.Helper()
		out, err := exec.Command("tar", "-tf", spool).CombinedOutput()
		if err != nil {
			t.Fatalf("GNU tar's listing: %v\n%s", err, out)
		}
		return strings.Fields(string(out))
	}
	for name, data := range differingTars() {
		spool := filepath.Join(t.TempDir(), "spool")
		write(t, spool, string(data), 0o600)
		raw := list(spool)
		// Each goes through, as the checks read it: what GNU tar alone saw is not in the copy.
		es, err := canonSpool(context.Background(), spool)
		if err != nil {
			t.Errorf("%s: refused: %v", name, err)
			continue
		}
		var checked []string
		r, err := os.Open(spool)
		if err != nil {
			t.Fatal(err)
		}
		tr := tar.NewReader(r)
		for {
			h, err := tr.Next()
			if err != nil {
				break
			}
			if h.Typeflag != tar.TypeXGlobalHeader {
				checked = append(checked, h.Name)
			}
		}
		r.Close()
		got := list(spool)
		if !slices.Equal(got, checked) {
			t.Errorf("%s: GNU tar reads %v of the copy, the checks %v", name, got, checked)
		}
		if slices.Equal(raw, checked) {
			t.Errorf("%s: the control, the raw tar, lists to GNU tar what the checks saw: %v", name, raw)
		}
		for _, e := range es {
			if slices.Contains(e.links, "storage/public") || slices.ContainsFunc(got, func(n string) bool { return n == "storage/sda" || n == "storage/suid" }) {
				t.Errorf("%s: the copy holds what the checks never saw: %v", name, got)
			}
		}
	}
}

// A copy keeps a sparse file's holes, as a snapshot's take made them (tar --sparse), its data
// and its size: GNU tar extracts it as the file it was, holes included where the filesystem
// has them. GNU tar where there is one.
func TestTarCopyKeepsHoles(t *testing.T) {
	t.Parallel()
	gnu := exec.Command("tar", "--version")
	if out, err := gnu.Output(); err != nil || !strings.Contains(string(out), "GNU tar") {
		t.Skip("no GNU tar")
	}
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
	for _, d := range []string{filepath.Join(src, "storage"), dst} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	f, err := os.Create(filepath.Join(src, "storage", "db"))
	if err != nil {
		t.Fatal(err)
	}
	const size = 8 << 20
	for _, at := range []int64{4096, 3 << 20} {
		if _, err := f.WriteAt([]byte("data at "+strconv.FormatInt(at, 10)), at); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
	f.Close()
	write(t, filepath.Join(src, "storage", "plain"), "plain\n", 0o640)
	for name, format := range map[string]string{"gnu": "gnu", "posix": "posix"} {
		spool := filepath.Join(dir, name+".tar")
		if out, err := exec.Command("tar", "-C", src, "--format="+format, "--sparse", "-cf", spool, "storage").CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if _, err := canonSpool(context.Background(), spool); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		out := filepath.Join(dst, name)
		if err := os.Mkdir(out, 0o755); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("tar", "-C", out, "-xf", spool).CombinedOutput(); err != nil {
			t.Fatalf("%s: GNU tar's extraction of the copy: %v\n%s", name, err, out)
		}
		for _, file := range []string{"db", "plain"} {
			want, got := readString(filepath.Join(src, "storage", file)), readString(filepath.Join(out, "storage", file))
			if got != want {
				t.Errorf("%s: %s differs (%d bytes, want %d)", name, file, len(got), len(want))
			}
		}
		var st syscall.Stat_t
		if err := syscall.Stat(filepath.Join(out, "storage", "db"), &st); err != nil {
			t.Fatal(err)
		}
		if st.Blocks*512 >= size/2 {
			t.Errorf("%s: the sparse file came back with %d bytes on disk, its holes filled", name, st.Blocks*512)
		}
		if fi, err := os.Stat(filepath.Join(out, "storage", "plain")); err != nil || fi.Mode().Perm() != 0o640 {
			t.Errorf("%s: a file's mode: %v (%v)", name, fi.Mode(), err)
		}
	}
}

// tarCopy runs canonSpool over data and returns the copy's members as archive/tar reads
// them, and as GNU tar lists them where there is one (nil otherwise); refused says the whole
// tar was refused, which extracts nothing.
func tarCopy(t *testing.T, data []byte) (checked []*tar.Header, gnu []string, refused bool) {
	t.Helper()
	spool := filepath.Join(t.TempDir(), "spool")
	write(t, spool, string(data), 0o600)
	if _, err := canonSpool(context.Background(), spool); err != nil {
		return nil, nil, true
	}
	b, err := os.ReadFile(spool)
	if err != nil {
		t.Fatal(err)
	}
	for tr := tar.NewReader(bytes.NewReader(b)); ; {
		h, err := tr.Next()
		if err != nil {
			break
		}
		if h.Typeflag != tar.TypeXGlobalHeader {
			checked = append(checked, h)
		}
	}
	if out, err := exec.Command("tar", "--version").Output(); err == nil && strings.Contains(string(out), "GNU tar") {
		out, err := exec.Command("tar", "-tf", spool).CombinedOutput()
		if err != nil {
			t.Fatalf("GNU tar's listing of the copy: %v\n%s", err, out)
		}
		gnu = strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	}
	return checked, gnu, false
}

// A regular file whose name ends with a slash is refused whole, by archive/tar's writer,
// which the copy leans on: archive/tar reads it as a file (only the old type '\0' becomes a
// directory there), and GNU tar 1.35 takes a regular member with a trailing slash for a
// directory (BSD's convention, extract.c) and does not skip its data, so it reads the file's
// bytes as headers: members the checks never saw (a block device, a link at a bind source).
// A copy that wrote the name as it came (a writer of devopsy's own, as the sparse one is)
// would bring the smuggling back.
func TestTarCopyRefusesAFileNamedAsADirectory(t *testing.T) {
	t.Parallel()
	const ustar = "ustar\x0000"
	inner := bytes.Join([][]byte{
		rawHeader("storage/sda", '4', 0, "", 0o666, ustar, "", 8),
		rawHeader("storage/public", '2', 0, "/", 0o777, ustar, "", -1),
	}, nil)
	data := bytes.Join([][]byte{
		rawHeader("storage/", '5', 0, "", 0o755, ustar, "", -1),
		rawHeader("storage/d/", '0', len(inner), "", 0o644, ustar, "", -1), inner,
		rawHeader("storage/after", '0', 0, "", 0o644, ustar, "", -1),
		make([]byte, 1024),
	}, nil)
	checked, gnu, refused := tarCopy(t, data)
	if refused {
		return
	}
	var names []string
	for _, h := range checked {
		names = append(names, h.Name)
		if h.Typeflag != tar.TypeDir && strings.HasSuffix(h.Name, "/") {
			t.Errorf("the copy holds %q as a file (type %q): GNU tar makes a directory of it and reads its %d bytes as headers", h.Name, h.Typeflag, h.Size)
		}
	}
	if gnu != nil && !slices.Equal(gnu, names) {
		t.Errorf("GNU tar reads %q of the copy, the checks %q", gnu, names)
	}
}

// A name or a link's target holding a NUL is refused, for every member: archive/tar refuses one
// in a pax path but takes one in GNU.sparse.name, a sparse file's name, and GNU tar reads a name
// as a C string, to the NUL, so the file would land under another name than the one checked
// (storage/public, where the checks saw "storage/public\x00x": a file a label excludes, or one
// written through a link of that name). And the hand-written sparse member refuses whatever
// archive/tar's writer refuses of its header, a NUL and a file's trailing slash among them.
func TestTarCopyRefusesANameWithANUL(t *testing.T) {
	t.Parallel()
	const ustar = "ustar\x0000"
	padded := func(b []byte) []byte { return append(b, make([]byte, (512-len(b)%512)%512)...) }
	records := paxRecord("GNU.sparse.major", "1") + paxRecord("GNU.sparse.minor", "0") +
		paxRecord("GNU.sparse.name", "storage/public\x00x") + paxRecord("GNU.sparse.realsize", "5")
	stored := append(padded([]byte("1\n0\n5\n")), "hello"...)
	data := bytes.Join([][]byte{
		rawHeader("storage/", '5', 0, "", 0o755, ustar, "", -1),
		rawHeader("PaxHeaders/x", 'x', len(records), "", 0o644, ustar, "", -1), padded([]byte(records)),
		rawHeader("GNUSparseFile.0/x", '0', len(stored), "", 0o644, ustar, "", -1), padded(stored),
		make([]byte, 1024),
	}, nil)
	if checked, _, refused := tarCopy(t, data); !refused {
		t.Errorf("a sparse name with a NUL copied as %v", checked)
	}
	for _, name := range []string{"storage/public\x00x", "storage/d/"} {
		w := newTarWriter(context.Background(), io.Discard, t.TempDir(), "sparse.")
		if err := w.writeSparse(&tar.Header{Name: name, Mode: 0o644}, 5, strings.NewReader("hello")); !errors.Is(err, errMember) {
			t.Errorf("the sparse member %q written by hand (%v)", name, err)
		}
	}
}

// A sparse file that is nearly all hole is read a megabyte at a time, never a block at a time,
// and lands as a map of a few blocks, never as its size in zeros; a size no disk holds (8 EiB,
// which would never end), or more than the disk it lands on holds, is refused. archive/tar reads
// a hole back as zeros, a cost of its size the copy cannot skip, so the reads are counted, never
// timed: a 64 GiB hole costs seconds whatever the chunk.
func TestTarCopyReadsHolesFast(t *testing.T) {
	t.Parallel()
	const ustar = "ustar\x0000"
	padded := func(b []byte) []byte { return append(b, make([]byte, (512-len(b)%512)%512)...) }
	hole := func(size string) string {
		records := paxRecord("GNU.sparse.major", "1") + paxRecord("GNU.sparse.minor", "0") +
			paxRecord("GNU.sparse.name", "storage/disk.img") + paxRecord("GNU.sparse.realsize", size)
		stored := padded([]byte("1\n" + size + "\n0\n"))
		spool := filepath.Join(t.TempDir(), "spool")
		write(t, spool, string(bytes.Join([][]byte{
			rawHeader("storage/", '5', 0, "", 0o755, ustar, "", -1),
			rawHeader("PaxHeaders/x", 'x', len(records), "", 0o644, ustar, "", -1), padded([]byte(records)),
			rawHeader("GNUSparseFile.0/disk.img", '0', len(stored), "", 0o644, ustar, "", -1), stored,
			make([]byte, 1024),
		}, nil)), 0o600)
		return spool
	}
	// 1 GiB, or half what the disk holds when it holds less: a size above it is refused.
	free := (&tarWriter{tmpDir: t.TempDir()}).free()
	size := min(1<<30, free/2)
	reads := &countedReads{r: io.LimitReader(zeros{}, size)}
	var out bytes.Buffer
	w := newTarWriter(context.Background(), &out, t.TempDir(), "sparse.")
	if err := w.writeSparse(&tar.Header{Name: "storage/disk.img", Mode: 0o644}, size, reads); err != nil {
		t.Fatalf("the copy: %v", err)
	}
	if most := size>>20 + 1; reads.n > most {
		t.Errorf("a hole of %d bytes read in %d reads, more than %d", size, reads.n, most)
	}
	if out.Len() > 8*blockSize {
		t.Errorf("a hole of %d bytes copied as %d bytes", size, out.Len())
	}
	if _, err := canonSpool(context.Background(), hole(strconv.FormatInt(size, 10))); err != nil {
		t.Fatalf("the copy of a take's tar: %v", err)
	}
	if _, err := canonSpool(context.Background(), hole("9223372036854775807")); !errors.Is(err, errMember) {
		t.Errorf("a sparse file of 8 EiB: %v", err)
	}
	if free < 1<<60 {
		if _, err := canonSpool(context.Background(), hole(strconv.FormatInt(2*free, 10))); !errors.Is(err, errMember) {
			t.Errorf("a sparse file larger than the disk: %v", err)
		}
	}
	// An interrupt ends it.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := canonSpool(ctx, hole("68719476736")); !errors.Is(err, context.Canceled) {
		t.Errorf("an interrupted copy: %v", err)
	}
}

// zeros reads as endless zeros, a hole as archive/tar reads it back.
type zeros struct{}

func (zeros) Read(b []byte) (int, error) { clear(b); return len(b), nil }

// countedReads counts the reads of r.
type countedReads struct {
	r io.Reader
	n int64
}

func (c *countedReads) Read(b []byte) (int, error) { c.n++; return c.r.Read(b) }

// What fails in writing the tar's copy (its file, a disk full) is said as the copy's, never as
// a tar cut short: the import's checks read it apart (checkImportTar), and stdin was whole.
func TestTarCopyFailureIsTheCopys(t *testing.T) {
	t.Parallel()
	if os.Getuid() == 0 {
		t.Skip("root writes in a directory it closed")
	}
	dir := t.TempDir()
	spool := filepath.Join(dir, "spool")
	write(t, spool, string(tarOf(t, map[string]string{"storage/f": "x\n"})), 0o600)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o700)
	var failed copyFailure
	if _, err := canonSpool(context.Background(), spool); !errors.As(err, &failed) {
		t.Errorf("a copy that cannot be written: %v", err)
	}
}

// differingTars are tars archive/tar and GNU tar read differently, from blocks written by hand
// (rawHeader), since archive/tar's writer never makes them: each hides from archive/tar, or
// names otherwise, a link at storage/public, a bind source, and the first also a block device
// (8,0, the server's first disk) and a setuid root file.
func differingTars() map[string][]byte {
	const ustar, gnu = "ustar\x0000", "ustar  \x00"
	padded := func(b []byte) []byte { return append(b, make([]byte, (512-len(b)%512)%512)...) }
	pax := func(records ...string) []byte {
		var body string
		for i := 0; i < len(records); i += 2 {
			body += paxRecord(records[i], records[i+1])
		}
		return append(rawHeader("PaxHeaders/x", 'x', len(body), "", 0o644, ustar, "", -1), padded([]byte(body))...)
	}
	long := func(name string) []byte {
		b := []byte(name + "\x00")
		return append(rawHeader("././@LongLink", 'L', len(b), "", 0o644, gnu, "", -1), padded(b)...)
	}
	dir := func(name string) []byte { return rawHeader(name, '5', 0, "", 0o755, ustar, "", -1) }
	link := func(name, target string) []byte { return rawHeader(name, '2', 0, target, 0o777, ustar, "", -1) }
	file := func(name, content string) []byte {
		return append(rawHeader(name, '0', len(content), "", 0o644, ustar, "", -1), padded([]byte(content))...)
	}
	end := make([]byte, 1024)
	inner := bytes.Join([][]byte{
		rawHeader("storage/sda", '4', 0, "", 0o666, ustar, "", 8),
		append(rawHeader("storage/suid", '0', 3, "", 0o4755, ustar, "", -1), padded([]byte("hi\n"))...),
		link("storage/public", "/"),
	}, nil)
	return map[string][]byte{
		"a GNU.sparse.size alone": bytes.Join([][]byte{dir("storage/"), pax("GNU.sparse.size", "0"),
			rawHeader("storage/blob", '0', len(inner), "", 0o644, ustar, "", -1), inner, file("storage/after", "x\n"), end}, nil),
		"a long name and a pax path": bytes.Join([][]byte{dir("storage/"), long("storage/zzz"), pax("path", "storage/public"), link("storage/ignored", "/"), end}, nil),
		"GNU.sparse.name, no sparse": bytes.Join([][]byte{dir("storage/"), pax("GNU.sparse.name", "storage/public"), link("storage/zzz", "/"), end}, nil),
		"a GNU header's prefix": bytes.Join([][]byte{dir("storage/"), dir("storage/aa/"), dir("storage/aa/storage/"),
			rawHeader("storage/public", '2', 0, "/", 0o777, gnu, "storage/aa", -1), end}, nil),
	}
}

// rawHeader is a tar header block of these fields as written (magic, ustar's or GNU's; a prefix;
// a device's major, -1 for none).
func rawHeader(name string, typeflag byte, size int, linkname string, mode int, magic, prefix string, devmajor int) []byte {
	h := make([]byte, 512)
	copy(h[0:100], name)
	copy(h[100:108], fmt.Sprintf("%07o\x00", mode))
	copy(h[108:116], "0000000\x00")
	copy(h[116:124], "0000000\x00")
	copy(h[124:136], fmt.Sprintf("%011o\x00", size))
	copy(h[136:148], "00000000000\x00")
	copy(h[148:156], "        ")
	h[156] = typeflag
	copy(h[157:257], linkname)
	copy(h[257:265], magic)
	if devmajor >= 0 {
		copy(h[329:337], fmt.Sprintf("%07o\x00", devmajor))
		copy(h[337:345], "0000000\x00")
	}
	copy(h[345:500], prefix)
	sum := 0
	for _, b := range h {
		sum += int(b)
	}
	copy(h[148:156], fmt.Sprintf("%06o\x00 ", sum))
	return h
}

// An --import whose connection is lost before the server started
// writing (a network gone during the upload) says so, as a release's
// does, rather than leaving the operator with ssh's line and exit 255.
// Found by hand (2026-10-27): nothing of devopsy's was said.
func TestImportLostBeforeWriteSays(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	_, errs, code := s.runIO([]string{"FAKE_SSH_LOST_IMPORT=1"}, tarOf(t, map[string]string{"storage/f": "x\n"}), "@prod", "--import", "app", "--yes")
	if code == 0 || !strings.Contains(errs, "devopsy: error:") {
		t.Errorf("an import whose connection was lost before its first write (%d) said nothing of what happened:\n%s", code, errs)
	}
}

// A complete sync whose take-over of the parent's history was written,
// its holds not derived (the child's own name gone and the registry out
// of reach), says so and marks the child so, never that the history could
// not be taken over (review round 4).
func TestSyncHoldsNotDerived(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev's release (%d):\n%s", code, out)
	}
	prod, dev := filepath.Join(s.root, "shop", "prod"), filepath.Join(s.root, "shop", "dev")
	// Each listing's app line replaced, its other services kept.
	setApp := func(list, line string) {
		t.Helper()
		var ls []string
		for _, l := range strings.SplitAfter(readString(list), "\n") {
			if f := strings.Split(l, "\t"); len(f) > 2 && f[2] == "app" {
				l = line
			}
			ls = append(ls, l)
		}
		write(t, list, strings.Join(ls, ""), 0o644)
	}
	setApp(releaseFile(t, filepath.Join(prod, "current"), images.ListFile), "shop-prod-app\tsha256:own\tapp\tpulled\tshop-prod-app@sha256:own\t\t\t11.8\tlatest\n")
	write(t, filepath.Join(prod, images.HistoryFile), "1\tapp\tran\tshop-prod-app\tsha256:own\tshop-prod-app@sha256:own\t11.8\tlatest\n", 0o644)
	// dev held on 12.1, its own 11.8.
	current := filepath.Join(dev, "current")
	setApp(releaseFile(t, current, images.ListFile), "shop-dev-app\tsha256:twelve\tapp\tpulled\tshop-dev-app@sha256:twelve\t\t\t12.1\tlatest\tshop-dev-app\tsha256:own\t\tshop-dev-app@sha256:own\t11.8\tlatest\n")
	write(t, releaseFile(t, current, images.ComposeFile), "services:\n  \"app\":\n    image: \"shop-dev-app@sha256:twelve\"\n    labels:\n      \"devopsy.digest\": \"shop-dev-app@sha256:twelve\"\n      \"devopsy.held\": \"2\"\n", 0o644)
	write(t, filepath.Join(dev, images.HistoryFile), "1\tapp\tran\tshop-dev-app\tsha256:own\tshop-dev-app@sha256:own\t11.8\tlatest\n2\tapp\tran\tshop-dev-app\tsha256:twelve\tshop-dev-app@sha256:twelve\t12.1\tlatest\n", 0o644)
	gone := []string{"FAKE_APP_VERSION=11.8", "FAKE_IMAGES=sha256:own=shop-dev-app@sha256:own sha256:twelve=shop-dev-app@sha256:twelve", "FAIL_PULL=1", "FAKE_GONE=shop-dev-app"}
	out, code := s.run(gone, "@dev", "--sync", "--yes")
	if code == 0 || !strings.Contains(out, "the copy is complete, but what runs on it could not be derived from its history") || strings.Contains(out, "its history could not be written") {
		t.Fatalf("a sync with its holds not derived (%d):\n%s", code, out)
	}
	if m := remote.ParseMark(readString(filepath.Join(dev, remote.SyncIncompleteFile))); m.Code != remote.IncompleteFinish || !strings.Contains(m.Why, "what runs on it could not be derived from its history") {
		t.Errorf("the mark: %q", readString(filepath.Join(dev, remote.SyncIncompleteFile)))
	}
}

// Through a user-level alias without source:, a remedy to release,
// restore or sync names remote.HintAddress, the resolved address, which
// works when copied: --vars set's release to apply a value, and
// --resolved's ways out of a restore's and a sync's mark.
func TestRemediesThroughAliasNameHintAddress(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, filepath.Join(filepath.Dir(s.project), "home", "config.yaml"), "releases:\n  root: "+s.root+"\naliases:\n  a-shop: {project: shop, to: \"devopsy@one:prod\"}\n", 0o644)
	s.releaseProd(nil)
	out, code := s.run([]string{"FAKE_DB_IMAGE=mariadb:12"}, "@a-shop", "--vars", "set", "FAKE_DB_IMAGE")
	if code != 0 || !strings.Contains(out, "$ devopsy @devopsy@one:prod --release") || strings.Contains(out, "$ devopsy @a-shop --release") {
		t.Errorf("--vars set's release hint through an alias without source (%d):\n%s", code, out)
	}
	base := filepath.Join(s.root, "shop", "prod")
	write(t, filepath.Join(base, remote.SyncIncompleteFile), remote.IncompleteLine("2026-10-22 10:00:00", "20261020100000", remote.IncompleteRestore, "it was cut", ""), 0o644)
	out, code = s.run(nil, "@a-shop", "--import", "db", "--resolved", "--yes")
	if code == 0 || !strings.Contains(out, "$ devopsy @devopsy@one:prod --snapshots restore 20261020100000") || strings.Contains(out, "$ devopsy @a-shop --snapshots") {
		t.Errorf("--resolved on a restore's mark through an alias without source (%d):\n%s", code, out)
	}
	write(t, filepath.Join(base, remote.SyncIncompleteFile), remote.IncompleteLine("2026-10-22 10:00:00", "vm1:live", remote.IncompleteCopy, "the copy was cut", ""), 0o644)
	out, code = s.run(nil, "@a-shop", "--import", "db", "--resolved", "--yes")
	if code == 0 || !strings.Contains(out, "$ devopsy @devopsy@one:prod --sync") || !strings.Contains(out, "$ devopsy @devopsy@one:prod --reset") || strings.Contains(out, "$ devopsy @a-shop --") {
		t.Errorf("--resolved on a sync's mark through an alias without source (%d):\n%s", code, out)
	}
}

// heldIn says whether a release's devopsy-compose.yaml, c, holds a service: a hold's label,
// or an image: other than a pin of ref, the service's own name (`<ref>@<digest>`, which
// every pulled service gets).
func heldIn(c, ref string) bool {
	for _, line := range strings.Split(c, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "image: "); ok && !strings.HasPrefix(strings.Trim(v, `"`), ref+"@") {
			return true
		}
	}
	return strings.Contains(c, images.HeldLabel)
}

// A reset cut during its wipe (its containers gone, mnt partly emptied, no owners given back)
// is completed by a reset alone: a sync, a release, a reload or a restore, full or --no-code,
// refuses before anything stops,
// --status says so, each naming the reset, and the reset that completes clears it. A sync
// there started the database on an entry left root's, which never came up.
func TestResetCutDuringItsWipe(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	dev := filepath.Join(s.root, "shop", "dev")
	out, code := s.run(nil, "@dev", "--snapshot")
	snap := snapshotID.FindStringSubmatch(out)
	if code != 0 || snap == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	// A reset whose wipe fails leaves its wipe's file, naming the reset's sync (the activity's
	// sweep tells its own wipe from another's by it).
	write(t, s.log+".shop-dev", "FAIL_DOWN=1\n", 0o644)
	if out, code := s.run(nil, "@dev", "--reset", "--yes"); code == 0 || !remote.SyncIDPattern.MatchString(strings.TrimSpace(readString(filepath.Join(dev, remote.SyncWipingFile)))) {
		t.Errorf("a reset whose wipe failed (%d): its wipe's file %q\n%s", code, readString(filepath.Join(dev, remote.SyncWipingFile)), out)
	}
	os.Remove(s.log + ".shop-dev")
	// What a reset cut in its wipe leaves: its mark and its wipe's.
	write(t, filepath.Join(dev, remote.SyncIncompleteFile), remote.IncompleteLine("2026-11-29 20:00:00", "devopsy@one:prod", remote.IncompleteCopy, "the copy was cut", ""), 0o644)
	write(t, filepath.Join(dev, remote.SyncWipingFile), "", 0o644)
	const says = "@dev was being reset when it was cut: its containers may be gone and its data partly emptied, and only a reset completes it"
	s.logs()
	for _, args := range [][]string{{"--sync", "--yes"}, {"--release"}, {"--reload"}, {"--snapshots", "restore", snap[1], "--yes"}, {"--snapshots", "restore", snap[1], "--no-code", "--yes"}} {
		out, code := s.run(nil, append([]string{"@dev"}, args...)...)
		docker, _ := s.logs()
		if code == 0 || !strings.Contains(out, "devopsy: error: "+says) || !strings.Contains(out, "$ devopsy @dev --reset\n") || strings.Contains(out, "sync it again") || strings.Contains(docker, " stop ") {
			t.Errorf("%v on a reset cut in its wipe (%d):\n%s\ndocker:\n%s", args, code, out, docker)
		}
	}
	if out, code := s.run(nil, "@dev", "--status"); code != statusWarned || !strings.Contains(out, "warning: a reset was cut while it wiped it: its containers may be gone and its data partly emptied, and only a reset completes it\n") || !strings.Contains(out, "$ devopsy @dev --reset\n") || strings.Contains(out, "--sync\n") {
		t.Errorf("--status of a reset cut in its wipe (%d):\n%s", code, out)
	}
	if out, code := s.run(nil, "@dev", "--reset", "--yes"); code != 0 || fileExists(filepath.Join(dev, remote.SyncWipingFile)) || fileExists(filepath.Join(dev, remote.SyncIncompleteFile)) {
		t.Errorf("the reset that completes it (%d):\n%s", code, out)
	}
}

// A release of a child while its --reset is in its wipe (the wipe's file there, the release
// lock held by the reset) is not told the reset was cut: the file says so only once nothing
// holds the lock (WipingCut), as the mark beside it does.
func TestReleaseDuringARunningResetIsNotCalledCut(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	// A reset in its wipe: its file, and the release lock held (its probes fail).
	write(t, filepath.Join(s.root, "shop", "dev", remote.SyncWipingFile), "", 0o644)
	bin := filepath.Join(t.TempDir(), "bin")
	write(t, filepath.Join(bin, "flock"), "#!/bin/sh\ncase \"$*\" in \"-n -s \"*\"/.lock true\") exit 1 ;; esac\nexec "+filepath.Join(filepath.Dir(s.root), "bin", "flock")+" \"$@\"\n", 0o755)
	out, _ := s.run([]string{"PATH=" + bin + ":" + filepath.Join(filepath.Dir(s.root), "bin") + ":/usr/bin:/bin"}, "@dev", "--release-no-sync")
	if strings.Contains(out, "when it was cut") || strings.Contains(out, "--reset") {
		t.Errorf("a release while a reset wipes, its lock held, is told the reset was cut:\n%s", out)
	}
}

// An import on a target interrupted while it updates the util image for its tar's check (the
// image over a week old) says "interrupted" and exits 130, devopsy's own exit for an
// interrupt, which ImportScript never takes for its devopsy killed (wasKilled): nothing says it
// was killed. The signal is the watcher's (a session gone), sent to the server's devopsy alone,
// as the script's trap does.
func TestImportInterruptedIsNotCalledKilled(t *testing.T) {
	t.Parallel()
	s := newImportSetup(t)
	// The fake's build holds until <wait>.go, having said who runs it.
	hold := `  "build "*)
    if [ -n "${FAKE_BUILD_WAIT:-}" ]; then echo "$PPID" >"$FAKE_BUILD_WAIT.pid"; mv "$FAKE_BUILD_WAIT.pid" "$FAKE_BUILD_WAIT"; waitFor "$FAKE_BUILD_WAIT.go" 20; fi
`
	if !strings.Contains(syncFakeDocker, "  \"build \"*)\n") {
		t.Fatal("the fake docker has no build case to hold")
	}
	s.fake("docker", strings.Replace(syncFakeDocker, "  \"build \"*)\n", hold, 1))
	wait := filepath.Join(s.tmp, "build")
	cmd, errs := s.start([]string{"FAKE_UTIL_CREATED=2020-01-01T00:00:00Z", "FAKE_BUILD_WAIT=" + wait},
		tarOf(t, map[string]string{"storage/file.txt": "imported\n"}), "@prod", "--import", "app", "--yes")
	waitFile(t, wait, "the util image's update", startWait, errs.String)
	pid, err := strconv.Atoi(strings.TrimSpace(readString(wait)))
	if err != nil {
		t.Fatalf("the build's parent: %v", err)
	}
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		t.Fatalf("the server's devopsy (%d): %v", pid, err)
	}
	_ = s.wait(cmd, errs, "an import interrupted in its util image's update")
	out := errs.String()
	if !strings.Contains(out, "devopsy: error: interrupted") || cmd.ProcessState.ExitCode() != 130 {
		t.Fatalf("the import was not interrupted where this test means it, or did not exit 130 (%d):\n%s", cmd.ProcessState.ExitCode(), out)
	}
	if strings.Contains(out, "was killed") {
		t.Errorf("an import that ended on its own, saying it was interrupted, is said to have been killed (%d):\n%s", cmd.ProcessState.ExitCode(), out)
	}
	if s.mark() != nil || fileExists(s.imported) {
		t.Errorf("the interrupted import left a mark %+v or imported", s.mark())
	}
}

// An import's tar check cancelled (the session gone while the server's devopsy reads the spool)
// is an interrupt as every other: errInterrupted in its error's chain, which failErr exits 130
// for, in the words "interrupted: nothing imported".
func TestImportTarCheckCancelledIsAnInterrupt(t *testing.T) {
	t.Parallel()
	spool := filepath.Join(t.TempDir(), "spool")
	write(t, spool, string(tarOf(t, map[string]string{"storage/file.txt": "imported\n"})), 0o600)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := checkImportTar(ctx, cli.SyncService{Name: "app"}, nil, t.TempDir(), spool)
	if !errors.Is(err, errInterrupted) {
		t.Fatalf("a cancelled tar check is no interrupt: %v", err)
	}
	if got, want := err.Error(), "interrupted: nothing imported"; got != want {
		t.Errorf("a cancelled tar check says %q, want %q", got, want)
	}
}

// startLogged is start with -v, its output into a file a test polls while it runs (waitText).
func (s *importSetup) startLogged(extra []string, stdin []byte, args ...string) (*exec.Cmd, string) {
	s.t.Helper()
	log := filepath.Join(s.t.TempDir(), "out")
	f, err := os.Create(log)
	if err != nil {
		s.t.Fatal(err)
	}
	s.t.Cleanup(func() { f.Close() })
	cmd := exec.Command(binary, append([]string{"-v"}, args...)...)
	cmd.Dir = s.project
	cmd.Env = append(append(append([]string{}, s.env...), s.syncSetup.env...), extra...)
	cmd.Stdin = bytes.NewReader(stdin)
	cmd.Stdout, cmd.Stderr = f, f
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.WaitDelay = time.Second
	if err := cmd.Start(); err != nil {
		s.t.Fatal(err)
	}
	return cmd, log
}

// waitText waits until the file at path holds text, up to startWait.
func waitText(t *testing.T, path, text, what string) {
	t.Helper()
	for start := time.Now(); !strings.Contains(readString(path), text); time.Sleep(50 * time.Millisecond) {
		if time.Since(start) > startWait {
			t.Fatalf("%s never happened:\n%s", what, readString(path))
		}
	}
}

// An import interrupted before its first write (its signal taken while it stops what the
// import stops) imports nothing, starts them again, says "interrupted: nothing imported" and
// exits 130, as every interrupt does. Without a target: on one, the session's answer comes
// before (awaitByte).
func TestImportInterruptedBeforeItsFirstWrite(t *testing.T) {
	t.Parallel()
	s := newImportSetup(t)
	stop := filepath.Join(s.tmp, "stop")
	cmd, log := s.startLogged([]string{"FAKE_STOP_WAIT=" + stop, "FAKE_APP=mnt+import"}, tarOf(t, map[string]string{"storage/file.txt": "imported\n"}), "--import", "app", "--yes")
	waitFile(t, stop, "the import's stop", startWait, func() string { return readString(log) })
	_ = cmd.Process.Signal(syscall.SIGINT)
	waitText(t, log, "debug: interrupted by interrupt", "the interrupt taken")
	write(t, stop+".go", "", 0o644)
	_ = cmd.Wait()
	if code := cmd.ProcessState.ExitCode(); code != 130 || !strings.Contains(readString(log), "devopsy: error: interrupted: nothing imported\n") || fileExists(filepath.Join(s.dot, "mnt", "storage", "file.txt")) {
		t.Errorf("an import interrupted before its first write (%d):\n%s", code, readString(log))
	}
}

// An import interrupted in its write, without a target where a Ctrl-C still reaches it (on one,
// SIGINT is ignored from the first write on, and a SIGTERM takes the same path), says
// "interrupted" and exits 130 (importRun.failed), as every interrupt does.
func TestImportInterruptedInItsWriteExits130(t *testing.T) {
	t.Parallel()
	s := newImportSetup(t)
	wait := filepath.Join(s.tmp, "hook")
	cmd, log := s.startLogged([]string{"FAKE_HOOK_WAIT=" + wait, "FAKE_DB=stream"}, []byte("rows\n"), "--import", "db", "--yes")
	waitFile(t, wait, "the import's hook", startWait, func() string { return readString(log) })
	_ = cmd.Process.Signal(syscall.SIGINT)
	waitText(t, log, "debug: interrupted by interrupt", "the interrupt taken")
	write(t, wait+".go", "", 0o644)
	_ = cmd.Wait()
	if code := cmd.ProcessState.ExitCode(); code != 130 || !strings.Contains(readString(log), "devopsy: error: import db: interrupted") {
		t.Errorf("an import interrupted in its write (%d):\n%s", code, readString(log))
	}
}

// A restore that completes takes from the record only what it started: a take killed in its
// stopped pass left db down and its line, the import's settle failed to start db (a snapshot line
// that fails to start fails the settle, which ImportScript's settleSync goes on past), and the
// import of app completed. Its restore keeps db's line, for the next settle to start, which
// --status names meanwhile.
func TestImportCompletedRestoreKeepsWhatItDidNotStart(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	base := filepath.Join(s.root, "shop", "prod")
	write(t, filepath.Join(base, remote.SyncStateFile), "snapshot 20261201000000 db\n", 0o644)
	write(t, s.log+".stopped.shop-prod", "db\n", 0o644)
	// db's first start fails (the fake's FAIL_START, for that call alone): the settle's.
	write(t, s.log+".shop-prod", "case \"$*\" in *\" start db\") [ -e \"$DOCKER_LOG.db-failed\" ] || { : >\"$DOCKER_LOG.db-failed\"; FAIL_START=shop-prod; } ;; esac\n", 0o644)
	_, errs, code := s.runIO(nil, tarOf(t, map[string]string{"storage/new.txt": "new\n"}), "@prod", "--import", "app", "--yes")
	if code != 0 || !fileExists(s.log+".db-failed") || !strings.Contains(readString(s.log+".stopped.shop-prod"), "db\n") {
		t.Fatalf("the import did not complete past a settle that failed to start db (%d): the case is not staged\n%s", code, errs)
	}
	if rec := readString(filepath.Join(base, remote.SyncStateFile)); !strings.Contains(rec, "snapshot 20261201000000 db\n") {
		t.Errorf("the import's completed restore removed the killed take's line, db still down: no settle starts it and --status names nothing (record %q)\n%s", rec, errs)
	}
}

// A landing that fails once an import completed offers its way out by the session's address,
// else by the environment's placeholder: inside its sync the sync mark's (a sync, a release that syncs, which a child's
// first release needs, a reset), never --resolved, which refuses a sync's mark; a plain import's
// --resolved.
func TestImportLandedFix(t *testing.T) {
	t.Parallel()
	known := remote.Session{Address: "dev", Hint: "vm1:dev"}
	for _, c := range []struct {
		inSync bool
		h      remote.Session
		cmds   string
		words  string
	}{
		{true, known, "devopsy @vm1:dev --sync|devopsy @vm1:dev --release-sync|devopsy @vm1:dev --reset", ""},
		{true, remote.Session{}, "devopsy @{environment} --sync|devopsy @{environment} --release-sync|devopsy @{environment} --reset", ""},
		{false, known, "devopsy @dev --import app --resolved", ""},
		{false, remote.Session{}, "devopsy @{environment} --import app --resolved", ""},
	} {
		fixes := importRun{name: "app", inSync: c.inSync}.landedFix(c.h)
		var cmds, words []string
		for _, f := range fixes {
			cmds = append(cmds, f.Cmds...)
			words = append(words, f.Text)
		}
		if strings.Join(cmds, "|") != c.cmds || c.cmds == "" && !strings.Contains(strings.Join(words, " "), c.words) {
			t.Errorf("in its sync %v, address %q: %+v; want %q, else words with %q", c.inSync, c.h.Hint, fixes, c.cmds, c.words)
		}
	}
}
