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
	"github.com/hanoii/devopsy-cli/internal/setup"
	"github.com/hanoii/devopsy-cli/internal/shutdown"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// Review round 3 (Mythos): the start's locks through the binary, on a release root as a server
// has it, which no other test reaches (the unit tests give the step its environments, and the
// end-to-end test's projects are no environments): the step finds the deploy user's
// environments itself, by the compose names their containers carry, an instance's included, and
// takes the lock the release scripts take, .lock in the environment's directory. It holds an
// environment's lock while compose starts its project, waits for one another holds, saying so,
// and starts the project once it is free, and starts by its container's id, never through
// compose, an environment a cut sync left its mark in. Everything started, the record goes and
// no lock stays held.
func TestShutdownStartLocksTheEnvironmentsOfTheReleaseRoot(t *testing.T) {
	t.Parallel()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home, config, bin, state := filepath.Join(tmp, "home"), filepath.Join(tmp, "config"), filepath.Join(tmp, "bin"), filepath.Join(tmp, "state")
	app, shop, blog := filepath.Join(home, "app", "prod"), filepath.Join(home, "shop", "prod"), filepath.Join(home, "blog", "eu", "prod")
	for _, d := range []string{config, state, filepath.Join(app, "releases"), filepath.Join(shop, "releases"), filepath.Join(blog, "releases")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(shop, remote.SyncIncompleteFile), "2026-01-01T00:00:00Z\tcopy\tvm1:prod\n", 0o644)
	record := setup.ShutdownRecordPath(filepath.Join(config, remote.ConfigFile))
	write(t, record, "a1\nb2\nc3\n", 0o600)
	log := filepath.Join(state, "docker.log")
	container := func(id, project, service string) string {
		return `{"id":"` + id + `","restart":"unless-stopped","running":false,"health":"","labels":{"com.docker.compose.project":"` + project + `","com.docker.compose.service":"` + service + `"}}`
	}
	write(t, filepath.Join(bin, "docker"), "#!/bin/sh\n"+testfile.Waits+`echo "$*" >>`+log+`
case "$*" in
  'info --format {{json .}}') echo '{"Name":"'"$(hostname)"'","SecurityOptions":["name=seccomp,profile=builtin"]}' ;;
  'inspect --type container --format '*' a1 b2 c3')
    echo '`+container("a1", "app-prod", "app")+`'
    echo '`+container("b2", "shop-prod", "web")+`'
    echo '`+container("c3", "blog-eu-prod", "web")+`' ;;
  # Held until the test looked at the environment's lock.
  'compose -p app-prod start -- app') : >`+state+`/app.began; waitFor `+state+`/app.go ;;
  'compose -p blog-eu-prod start -- web'|'start b2') ;;
  *) echo "unexpected: $*" >&2; exit 9 ;;
esac
`, 0o755)
	// Another change holds blog/eu/prod, as a release's script does.
	held, err := pathlock.Take(filepath.Join(blog, ".lock"), "blog", syscall.LOCK_EX, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*startWait)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, remote.ShutdownStepFlag, "start")
	cmd.WaitDelay = time.Second
	cmd.Dir = home
	cmd.Env = []string{"PATH=" + bin + ":" + fakeBin(t) + ":/usr/bin:/bin", "HOME=" + home, remote.HostRootEnv + "=" + filepath.Join(tmp, "host"), "DEVOPSY_HOME=" + config}
	var out lockedBuffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- cmd.Wait() }()
	// until waits for what, which the step's own end, an error, never brings.
	until := func(what string, ok func() bool) {
		t.Helper()
		deadline := time.Now().Add(startWait)
		for !ok() {
			select {
			case err := <-ended:
				t.Fatalf("the start ended (%v) before %s:\n%s", err, what, out.String())
			default:
			}
			if time.Now().After(deadline) {
				t.Fatalf("no %s:\n%s", what, out.String())
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	until("start of app-prod through compose", func() bool { return fileExists(filepath.Join(state, "app.began")) })
	if lockFree(t, app) {
		t.Errorf("app/prod's release lock is free while compose starts app-prod")
	}
	until("wait said for blog/eu/prod's lock", func() bool { return strings.Contains(out.String(), "waiting for blog-eu-prod's release lock") })
	calls := func() []string { return strings.Split(strings.TrimSpace(readString(log)), "\n") }
	if slices.Contains(calls(), "compose -p blog-eu-prod start -- web") {
		t.Errorf("blog-eu-prod started while another held its release lock: %v", calls())
	}
	held.Close()
	write(t, filepath.Join(state, "app.go"), "", 0o644)
	if err := <-ended; err != nil {
		t.Fatalf("the start: %v\n%s", err, out.String())
	}
	got := calls()
	for _, want := range []string{"compose -p app-prod start -- app", "compose -p blog-eu-prod start -- web", "start b2"} {
		if !slices.Contains(got, want) {
			t.Errorf("no %q: %v\n%s", want, got, out.String())
		}
	}
	if slices.ContainsFunc(got, func(c string) bool { return strings.HasPrefix(c, "compose -p shop-prod ") }) {
		t.Errorf("shop-prod, which a cut sync left its mark in, started through compose: %v", got)
	}
	if fileExists(record) {
		t.Errorf("the record left after a start that started everything: %q\n%s", readString(record), out.String())
	}
	for _, base := range []string{app, shop, blog} {
		if !lockFree(t, base) {
			t.Errorf("%s's release lock still held after the start", base)
		}
	}
}

// Review round 3 (Mythos), a bug: where an operation was cut, the start starts the project's
// recorded containers by their ids, taking them for what ran when the operation was cut, so
// what the operation stopped stays down. That holds for an operation cut before the shutdown,
// whose stops were down already when the stop wrote its record. It does not for one that began
// after the boot, on containers the shutdown had stopped and the start had not reached yet (it
// held the lock the start waited for): that operation stopped nothing, since nothing ran, so
// its mark keeps nothing down by itself, and the record lists the very services its data
// belongs to. A sync, an import or a restore begun right after a reboot and cut in its copy
// then lets the lock go, the start takes it, finds the mark and starts the database by its id
// on the half copy: what the mark is there to prevent (internals/syncs.md, "started there, a
// database would run on a half copy"). The same happens later to what a start left in the
// record (a lock held past its wait, a start that failed) once an operation is cut there: the
// next start of Docker, or --server-setup, starts it by its id under the mark.
//
// A project whose environment an operation was cut in while the start waited for its lock stays
// down, and in the record: its mark is of an operation that ran on what the shutdown stopped.
func TestShutdownStartLeavesDownWhatACutSinceTheShutdownLeft(t *testing.T) {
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
	s.bases = func() map[string]string { return map[string]string{"app-prod": base} }
	// A sync into app/prod begun after the boot, its services down: it holds the release lock.
	sync, err := pathlock.Take(filepath.Join(base, ".lock"), "app", syscall.LOCK_EX, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sync.Close()
	f.events = nil
	done := make(chan struct{})
	go func() { s.start(context.Background()); close(done) }()
	deadline := time.Now().Add(startWait)
	for !strings.Contains(out.String(), "waiting for app-prod's release lock") {
		if time.Now().After(deadline) {
			t.Fatalf("the start did not wait for the lock: %q", out.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Cut in its copy: the mark, and the lock let go.
	if err := testfile.Write(filepath.Join(base, remote.SyncIncompleteFile), []byte("2026-01-01T00:00:00Z\tcopy\tvm1:prod\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sync.Close()
	<-done
	f.mu.Lock()
	events := slices.Clone(f.events)
	f.mu.Unlock()
	if slices.ContainsFunc(events, func(e string) bool { return strings.HasPrefix(e, "begin start ") && strings.Contains(e, " ad") }) {
		t.Errorf("the database started on the half copy of a sync cut since the boot: %v\n%s", events, out.String())
	}
	data, _ := os.ReadFile(s.record)
	if got := shutdown.ParseRecord(data); !slices.Contains(got, "ad") {
		t.Errorf("the record: %v, want the database kept for a start once the sync completed", got)
	}
}

// Review round 3 (Mythos), a bug: a project whose release lock is held past the start's wait
// stays in the record, on the rule that the lock's holder starts its services itself. A release
// does (an operator's or CI's right after a reboot, which holds the lock for minutes while it
// fetches or builds): its up starts the containers the shutdown stopped, the unchanged ones
// (a database) under the very ids the record keeps. Nothing then takes them out of the record:
// --server-info says W0017 though everything runs, and the record goes on listing them as what
// the shutdown stopped, until Docker's next start or --server-setup. A service among them that
// someone stops meanwhile, by hand or a sync that is then cut (its mark there to keep it down),
// is started again at that next start of Docker, and a shutdown before it merges it into its
// own record (an earlier record's containers that do not run): what round 2 found of a start
// that failed part of its record, back through the lock.
//
// What the holder of a project's lock brought back is Docker's policy's again: stopped by hand
// since, the next start of Docker leaves it down.
func TestShutdownRecordForgetsWhatItsLocksHolderBroughtBack(t *testing.T) {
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
	s.bases = func() map[string]string { return map[string]string{"app-prod": base} }
	// A release of app/prod right after the boot: it holds the lock past the start's wait.
	release, err := pathlock.Take(filepath.Join(base, ".lock"), "app", syscall.LOCK_EX, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer release.Close()
	s.wait = 200 * time.Millisecond
	s.start(context.Background())
	if f.cs[0].Running || f.cs[1].Running {
		t.Fatalf("app-prod started while a release held its lock: %v\n%s", f.events, out.String())
	}
	// The release's up starts both, the same containers, and it ends.
	ctx := context.Background()
	if err := f.run(ctx, "start", "a1", "ad"); err != nil {
		t.Fatal(err)
	}
	release.Close()
	// Days later the database is stopped by hand, then Docker starts again (its upgrade).
	if err := f.run(ctx, "stop", "ad"); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.events = nil
	f.mu.Unlock()
	s.wait = time.Minute
	s.start(ctx)
	f.mu.Lock()
	events, running := slices.Clone(f.events), f.cs[1].Running
	f.mu.Unlock()
	if running {
		t.Errorf("the database, back with the release and stopped by hand since, started again at Docker's next start: %v\n%s", events, out.String())
	}
}
