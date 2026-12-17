package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/pathlock"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/setup"
	"github.com/hanoii/devopsy-cli/internal/shutdown"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// Review round 4 (Opus), a bug: a start that waited for a project's lock and then found a cut
// there keeps the project down and in the record, the cut being of an operation begun after the
// shutdown, on what the shutdown stopped (TestShutdownStartLeavesDownWhatACutSinceTheShutdownLeft).
// The record keeps the ids alone, not why: the next start (Docker's next start, or --server-setup,
// W0017's fix) finds the lock free and the mark still there, takes the cut for one from before the
// shutdown and starts the project by its containers' ids, the database included, on the half copy.
// The same follows a project kept because its lock stayed held past the start's bound, its holder
// (a sync begun after the boot) cut later: the first start saw no cut at all, the next one starts
// it by its ids under the mark. Each case is a start after a first one, the lock then free.
func TestShutdownNextStartLeavesDownWhatACutSinceTheShutdownLeft(t *testing.T) {
	t.Parallel()
	for _, held := range []string{"cut while the start waited", "held past the start's bound"} {
		t.Run(held, func(t *testing.T) {
			t.Parallel()
			f := &fakeShutdownDocker{cs: []*shutdown.Container{
				sc("a1", "app-prod", "app", "unless-stopped"),
				sc("ad", "app-prod", "database", "unless-stopped"),
			}}
			s, out, _ := shutdownSetup(t, f)
			s.stop(context.Background())
			base := filepath.Join(t.TempDir(), "app", "prod")
			if err := os.MkdirAll(base, 0o700); err != nil {
				t.Fatal(err)
			}
			s.envs = ownEnvs(map[string]string{"app-prod": base})
			// A sync into app/prod begun after the boot, its services down: it holds the lock.
			sync, err := pathlock.Take(filepath.Join(base, ".lock"), "app", syscall.LOCK_EX, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer sync.Close()
			cut := func() {
				if err := testfile.Write(filepath.Join(base, remote.SyncIncompleteFile), []byte("2026-01-01T00:00:00Z\tcopy\tvm1:prod\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				sync.Close()
			}
			if held == "cut while the start waited" {
				done := make(chan struct{})
				go func() { s.start(context.Background()); close(done) }()
				deadline := time.Now().Add(startWait)
				for !strings.Contains(out.String(), "waiting for app-prod's release lock") {
					if time.Now().After(deadline) {
						t.Fatalf("the start did not wait for the lock: %q", out.String())
					}
					time.Sleep(10 * time.Millisecond)
				}
				cut()
				<-done
			} else {
				s.bound = 2 * time.Second
				s.start(context.Background())
				cut()
			}
			data, _ := os.ReadFile(s.record)
			if got := shutdown.ParseRecord(data); !slices.Contains(got, "ad") || f.cs[1].Running {
				t.Fatalf("the first start: the record %v, the database running %v; want it down and kept\n%s", got, f.cs[1].Running, out.String())
			}
			// The next start of Docker, the lock free, the mark still there.
			f.mu.Lock()
			f.events = nil
			f.mu.Unlock()
			s.start(context.Background())
			f.mu.Lock()
			events := slices.Clone(f.events)
			f.mu.Unlock()
			if f.cs[1].Running {
				t.Errorf("the next start started the database on the half copy of a sync cut since the shutdown: %v\n%s", events, out.String())
			}
		})
	}
}

// Review round 4 (Opus), a bug: the start holds the lock of every environment it acts on to its
// own end, those of projects it started long before included, while it waits for one another
// holds. A sync on one server holds its child's lock while its push takes the parent's, shared:
// begun after the boot into a child the record lists, it holds the child's lock the start waits
// for, while its push waits for the parent's lock, which the start holds, its project started,
// until it gets the child's. Neither moves until the push's own lock wait gives up (lockWait, 10
// minutes), the sync then failing, and every environment on the server stays locked meanwhile.
// The same lets a project user, by holding its own environment's lock (a release of its own right
// after the boot, or its hold's process, which is its to trace, never saying held), keep every
// environment of the deploy user's locked for the whole start, 14 minutes. Here the push waits 3
// seconds for the parent's lock, which the start took and has no more use for once the parent's
// project started.
func TestShutdownStartLetsGoOfAStartedProjectsLock(t *testing.T) {
	t.Parallel()
	f := &fakeShutdownDocker{cs: []*shutdown.Container{
		sc("a1", "app-prod", "app", "unless-stopped"),
		sc("c1", "app-staging", "app", "unless-stopped"),
	}}
	s, out, _ := shutdownSetup(t, f)
	s.stop(context.Background())
	root := t.TempDir()
	prod, staging := filepath.Join(root, "app", "prod"), filepath.Join(root, "app", "staging")
	for _, d := range []string{prod, staging} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	s.envs = ownEnvs(map[string]string{"app-prod": prod, "app-staging": staging})
	s.bound, s.wait = 10*time.Second, 300*time.Millisecond
	// The sync's holder on app/staging, begun after the boot.
	holder, err := pathlock.Take(filepath.Join(staging, ".lock"), "staging", syscall.LOCK_EX, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	done := make(chan struct{})
	go func() { s.start(context.Background()); close(done) }()
	deadline := time.Now().Add(startWait)
	for !strings.Contains(out.String(), "waiting for app-staging's release lock") || f.at("end compose -p app-prod start -- app") < 0 {
		if time.Now().After(deadline) {
			t.Fatalf("the start neither started app-prod nor waited for app-staging's lock:\n%s", out.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	// The sync's push takes the parent's lock shared, as PushScript does, its wait bounded.
	push, err := takeLock(filepath.Join(prod, ".lock"), syscall.LOCK_SH, boundedWait{what: "the push's lock", bound: 3 * time.Second}, report.New(&lockedBuffer{}, false, 0))
	if err != nil {
		t.Errorf("the sync's push did not get app/prod's lock, which the start held with app-prod started long before, waiting for app/staging's, which the sync held: %v", err)
	} else {
		push.Close()
	}
	holder.Close()
	<-done
}

// Review round 4 (Opus), a bug: the start reads every project user's environments (startEnvs,
// treeEnvironments) one user after another, up to 30 seconds each (doorTreeWait), before it asks
// for any lock or starts anything, and no signal cuts that read. The read runs as the project
// user, its process that user's to trace and its tree that user's to fill (a FIFO where the read
// opens a file), so one project user makes every project on the server, the deploy user's proxy
// included, start 30 seconds later at every boot, and the start not end on a shutdown's SIGTERM
// for as long. Here the project user's read hangs, and app-prod, the deploy user's, must start
// well before that read's bound.
func TestShutdownStartNotHeldByAProjectUsersRead(t *testing.T) {
	t.Parallel()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home, config, bin, state := filepath.Join(tmp, "home"), filepath.Join(tmp, "config"), filepath.Join(tmp, "bin"), filepath.Join(tmp, "state")
	tree := filepath.Join(tmp, "users", "shop")
	for _, d := range []string{config, state, filepath.Join(tmp, "space"), filepath.Join(home, "app", "prod", "releases"), filepath.Join(tree, "prod", "releases")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(config, "config.yaml"), "door:\n  space: "+filepath.Join(tmp, "space")+"\n  users:\n    devopsy-shop: {project: shop, tree: "+tree+"}\n", 0o644)
	record := setup.ShutdownRecordPath(filepath.Join(config, remote.ConfigFile))
	write(t, record, "a1\nb2\n", 0o600)
	log := filepath.Join(state, "docker.log")
	container := func(id, project, service, more string) string {
		return `{"id":"` + id + `","restart":"unless-stopped","running":false,"health":"","labels":{"com.docker.compose.project":"` + project + `","com.docker.compose.service":"` + service + `"` + more + `}}`
	}
	write(t, filepath.Join(bin, "docker"), "#!/bin/sh\n"+`echo "$*" >>`+log+`
case "$*" in
  'info --format {{json .}}') echo '{"Name":"'"$(hostname)"'","SecurityOptions":["name=seccomp,profile=builtin"]}' ;;
  'inspect --type container --format '*)
    for id in "$@"; do
      case "$id" in
        a1) echo '`+container("a1", "app-prod", "app", "")+`' ;;
        b2) echo '`+container("b2", "shop-prod", "web", `,"devopsy.door":"devopsy-shop"`)+`' ;;
      esac
    done ;;
  'compose -p app-prod start -- app'|'start b2') ;;
  *) echo "unexpected: $*" >&2; exit 9 ;;
esac
`, 0o755)
	// The project user's read of its environments hangs until the test lets it go.
	write(t, filepath.Join(bin, "sudo"), "#!/bin/sh\n"+testfile.Waits+`echo "$*" >>`+filepath.Join(state, "sudo.log")+`
waitFor `+filepath.Join(state, "sudo.go")+` 60
exit 1
`, 0o755)
	ctx, cancel := context.WithTimeout(context.Background(), 2*startWait)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, remote.ShutdownStepFlag, "start")
	cmd.WaitDelay = time.Second
	cmd.Dir = home
	cmd.Env = []string{"PATH=" + bin + ":" + fakeBin(t) + ":/usr/bin:/bin", "HOME=" + home, remote.HostRootEnv + "=" + filepath.Join(tmp, "host"), "DEVOPSY_HOME=" + config}
	var out lockedBuffer
	cmd.Stdout, cmd.Stderr = &out, &out
	began := time.Now()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- cmd.Wait() }()
	started := func() bool { return strings.Contains(readString(log), "compose -p app-prod start -- app\n") }
	for !started() && time.Since(began) < 10*time.Second {
		time.Sleep(50 * time.Millisecond)
	}
	if !started() {
		t.Errorf("app-prod, the deploy user's, not started 10 seconds into the start, a project user's read of its environments hanging (asked: %q)\n%s", readString(filepath.Join(state, "sudo.log")), out.String())
	}
	write(t, filepath.Join(state, "sudo.go"), "", 0o644)
	if err := <-ended; err != nil {
		t.Fatalf("the start: %v\n%s", err, out.String())
	}
	if !started() {
		t.Errorf("app-prod never started:\n%s", out.String())
	}
}
