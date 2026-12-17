package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/pathlock"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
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
