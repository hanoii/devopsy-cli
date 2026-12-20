package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/pathlock"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// Waits one after another through a sharedBound share its bound: the second, once the first
// waited most of it, is bounded by what is left, said so, and both end within the bound.
func TestSharedBoundSharesItsBound(t *testing.T) {
	t.Parallel()
	b := newSharedBound(2 * time.Second)
	var out bytes.Buffer
	log := report.New(&out, false, 0)
	start := time.Now()
	freed := start.Add(1400 * time.Millisecond)
	if err := b.wait(boundedWait{what: "the first lock"}, context.Background(), log, func() (bool, error) { return time.Now().After(freed), nil }); err != nil {
		t.Fatalf("the first wait: %v\n%s", err, out.String())
	}
	err := b.wait(boundedWait{what: "the second lock"}, context.Background(), log, func() (bool, error) { return false, nil })
	if took := time.Since(start); err == nil || took > 2700*time.Millisecond {
		t.Errorf("two waits sharing 2 seconds took %s (%v)", took.Round(100*time.Millisecond), err)
	}
	if !regexp.MustCompile(`(?m)^devopsy: waiting for the second lock, up to [0-9]+ms$`).MatchString(out.String()) {
		t.Errorf("the second wait does not say what is left of the bound:\n%s", out.String())
	}
}

// A lock taken in Go is waited for as the scripts' lockWait waits: nothing said when it is
// free at once, the wait said with its bound and its end with the time it took, a bound that
// ends it an error saying so, a cancelled one ending at once, and one whose failure its caller
// drops saying it went on without what it waited for.
func TestBoundedWait(t *testing.T) {
	t.Parallel()
	free := func(after int) func() (bool, error) {
		n := 0
		return func() (bool, error) { n++; return n > after, nil }
	}
	// Free once d has passed since its first try.
	sinceStart := func(d time.Duration) func() (bool, error) {
		var first time.Time
		return func() (bool, error) {
			if first.IsZero() {
				first = time.Now()
			}
			return time.Since(first) >= d, nil
		}
	}
	for _, c := range []struct {
		name  string
		w     boundedWait
		try   func() (bool, error)
		ctx   func() context.Context
		err   string
		lines string // a pattern the whole output matches
	}{
		{"free at once", boundedWait{what: "another edit of keys"}, free(0), nil, "", `^$`},
		{"free after a wait", boundedWait{what: "another edit of keys", bound: time.Minute}, free(3), nil, "",
			`^devopsy: waiting for another edit of keys, up to a minute\ndevopsy: done waiting for another edit of keys \(<1s\)\n$`},
		{"held by another", boundedWait{what: "the server's images", held: "a removal"}, free(1), nil, "",
			`^devopsy: waiting for the server's images, held by a removal, up to 10 minutes\ndevopsy: done waiting for the server's images \(<1s\)\n$`},
		{"never free", boundedWait{what: "another edit of keys", bound: 300 * time.Millisecond}, free(1 << 30), nil,
			"another edit of keys did not end in 300ms", `^devopsy: waiting for another edit of keys, up to 300ms\n$`},
		{"never free, held", boundedWait{what: "the server's images", held: "a removal", bound: time.Second}, free(1 << 30), nil,
			"the server's images still held by a removal after a second", `^devopsy: waiting for the server's images, held by a removal, up to a second\n$`},
		{"cancelled", boundedWait{what: "x"}, free(1 << 30), func() context.Context {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			return ctx
		}, "interrupted", `^devopsy: waiting for x, up to 10 minutes\n$`},
		{"an error trying", boundedWait{what: "x"}, func() (bool, error) { return false, errors.New("bad lock") }, nil, "bad lock", `^$`},
		// A quiet wait says nothing when it ends within its quiet stretch, and is said once past it.
		{"quiet, done within it", boundedWait{what: "a check", bound: time.Minute, quiet: time.Minute}, free(3), nil, "", `^$`},
		{"quiet, done past it", boundedWait{what: "a check", bound: time.Minute, quiet: 200 * time.Millisecond}, sinceStart(500 * time.Millisecond), nil, "",
			`^devopsy: waiting for a check, up to a minute\ndevopsy: done waiting for a check \(<1s\)\n$`},
		{"quiet, never done", boundedWait{what: "a check", bound: 300 * time.Millisecond, quiet: time.Minute}, free(1 << 30), nil,
			"a check did not end in 300ms", `^devopsy: waiting for a check, up to 300ms\n$`},
		// A wait whose failure its caller drops (an ask) says it went on, so its start is not the
		// last word, whether it failed or reached its bound.
		{"dropped, failed", boundedWait{what: "the log", quiet: 100 * time.Millisecond, dropped: true}, func() func() (bool, error) {
			wait := sinceStart(300 * time.Millisecond)
			return func() (bool, error) {
				if ok, _ := wait(); ok {
					return false, errors.New("lost")
				}
				return false, nil
			}
		}(), nil, "lost", `^devopsy: waiting for the log, up to 10 minutes\ndevopsy: went on without the log\n$`},
		{"dropped, never done", boundedWait{what: "the log", bound: 300 * time.Millisecond, dropped: true}, free(1 << 30), nil,
			"the log did not end in 300ms", `^devopsy: waiting for the log, up to 300ms\ndevopsy: went on without the log\n$`},
		{"dropped, failed unsaid", boundedWait{what: "the log", quiet: time.Minute, dropped: true}, func() (bool, error) { return false, errors.New("lost") }, nil, "lost", `^$`},
	} {
		var out bytes.Buffer
		ctx := context.Background()
		if c.ctx != nil {
			ctx = c.ctx()
		}
		start := time.Now()
		err := c.w.wait(ctx, report.New(&out, false, 0), c.try)
		took := time.Since(start)
		if (err == nil) != (c.err == "") || err != nil && err.Error() != c.err {
			t.Errorf("%s: %v, want %q", c.name, err, c.err)
		}
		if !regexp.MustCompile(c.lines).MatchString(out.String()) {
			t.Errorf("%s: said\n%s", c.name, out.String())
		}
		// Bounded by its own bound, plus a try at most.
		if bound := c.w.bound; c.err != "" && bound > 0 && (took < bound || took > bound+2*waitEvery+time.Second) {
			t.Errorf("%s: ended after %s, its bound %s", c.name, took, bound)
		}
		if c.ctx != nil && took > time.Second {
			t.Errorf("%s: ended after %s", c.name, took)
		}
	}
	// A wait given done tries again as it closes, not at its next tick.
	done := make(chan struct{})
	time.AfterFunc(100*time.Millisecond, func() { close(done) })
	closed := func() (bool, error) {
		select {
		case <-done:
			return true, nil
		default:
			return false, nil
		}
	}
	start := time.Now()
	if err := (boundedWait{what: "a check", bound: time.Minute, every: time.Minute, quiet: time.Minute, done: done}).wait(context.Background(), report.New(io.Discard, false, 0), closed); err != nil || time.Since(start) > 10*time.Second {
		t.Errorf("a wait given done: %v, after %s", err, time.Since(start))
	}
	for d, want := range map[time.Duration]string{time.Minute: "a minute", 10 * time.Minute: "10 minutes", time.Second: "a second", 30 * time.Second: "30 seconds", 1500 * time.Millisecond: "1.5s"} {
		if got := boundWords(d); got != want {
			t.Errorf("boundWords(%s) = %q, want %q", d, got, want)
		}
	}
}

// The server's image lock in Go is taken as the scripts' image_lock takes it: its wait said
// and bounded, a take that never waits busy at once, and an exclusive one let go when Docker
// does not answer, since a removal then reads every image as gone.
func TestImagesLock(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	answers, silent := filepath.Join(root, "docker"), filepath.Join(root, "silent")
	write(t, answers, "#!/bin/sh\n[ \"$1\" = version ]\n", 0o755)
	write(t, silent, "#!/bin/sh\necho 'Cannot connect to the Docker daemon' >&2\nexit 1\n", 0o755)
	var said bytes.Buffer
	log := report.New(&said, false, 0)
	held, err := os.OpenFile(filepath.Join(root, remote.ImagesLock), os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if err := syscall.Flock(int(held.Fd()), syscall.LOCK_SH); err != nil {
		t.Fatal(err)
	}
	// Shared beside a shared holder: at once, nothing said.
	unlock, err := imagesLock{root: root, how: syscall.LOCK_SH, docker: silent}.take(context.Background(), log)
	if err != nil || said.Len() != 0 {
		t.Fatalf("shared beside a shared holder: %v\n%s", err, said.String())
	}
	unlock()
	// Exclusive, never waiting: busy.
	if _, err := (imagesLock{root: root, how: syscall.LOCK_EX, now: true, docker: answers}).take(context.Background(), log); !errors.Is(err, errImagesBusy) || said.Len() != 0 {
		t.Errorf("now, held: %v\n%s", err, said.String())
	}
	// Exclusive, waiting: said, and ended by its bound, its holders named as the scripts'
	// image_holders names them (imageHolders): a live holder's file, a dead one's skipped.
	holders := filepath.Join(root, remote.ImagesHolders)
	write(t, filepath.Join(holders, strconv.Itoa(os.Getpid())), remote.HolderLine(time.Now().Add(-90*time.Second), "shop-prod", "fetching"), 0o600)
	write(t, filepath.Join(holders, "999999999"), remote.HolderLine(time.Now(), "gone", "fetching"), 0o600)
	_, err = imagesLock{root: root, how: syscall.LOCK_EX, bound: 300 * time.Millisecond, docker: answers}.take(context.Background(), log)
	if err == nil || !regexp.MustCompile(`^the server's images still held by shop-prod \(fetching, 1m3[01]s\) after 300ms$`).MatchString(err.Error()) ||
		!regexp.MustCompile(`devopsy: waiting for the server's images, held by shop-prod \(fetching, 1m3[01]s\), up to 300ms\n`).MatchString(said.String()) {
		t.Errorf("waited for: %v\n%s", err, said.String())
	}
	if got := imageHolders(t.TempDir(), time.Now()); got != "another release" {
		t.Errorf("no holder's file: %q", got)
	}
	// A wait its bound ended is told apart, through a removal's wrapping, from a take that
	// never waits finding the lock busy: --gc stops its snapshots after the first.
	if !errors.As(fmt.Errorf("%w: 20261025120000 stays", err), new(waitEnded)) || errors.As(errImagesBusy, new(waitEnded)) {
		t.Errorf("a wait ended not told apart: %v", err)
	}
	// Free, exclusive: taken while Docker answers, let go when it does not.
	if err := syscall.Flock(int(held.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if _, err := (imagesLock{root: root, how: syscall.LOCK_EX, now: true, docker: silent}).take(context.Background(), log); err == nil || err.Error() != "Docker is not answering" {
		t.Errorf("Docker not answering: %v", err)
	}
	if ok, err := tryFlock(held, syscall.LOCK_EX); !ok || err != nil {
		t.Fatalf("the lock kept with Docker not answering: %v", err)
	}
	_ = syscall.Flock(int(held.Fd()), syscall.LOCK_UN)
	unlock, err = imagesLock{root: root, how: syscall.LOCK_EX, now: true, docker: answers}.take(context.Background(), log)
	if err != nil {
		t.Fatalf("exclusive, free: %v", err)
	}
	if ok, _ := tryFlock(held, syscall.LOCK_SH); ok {
		t.Error("an exclusive take let a shared one in")
	}
	unlock()
	// The lock and its holders are this user's alone, one made open before closed by a take:
	// flock takes any descriptor, a read-only one too, so another user able to open the lock
	// (a project user, where the release root is one it enters) would hold every removal.
	unlock, _, err = imagesLockAt(root, syscall.LOCK_SH, "shop", "fetching")
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]fs.FileMode{
		filepath.Join(root, remote.ImagesLock):                               0o600,
		filepath.Join(root, remote.ImagesHolders):                            0o700,
		filepath.Join(root, remote.ImagesHolders, strconv.Itoa(os.Getpid())): 0o600,
	} {
		if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != want {
			t.Errorf("%s: %v (%v), want %v", filepath.Base(path), fi.Mode(), err, want)
		}
	}
	unlock()
}

// A command's exit from its error (failErr): a lock wait that gave up exits
// remote.LockGaveUpExit only where its site marked it (lockGaveUp, a wait before anything
// changed), so a caller runs it again; unmarked, wherever it is in the chain, 1, since a wait
// after a change is no "nothing changed"; an interrupt 130; a usage error cli.UsageCode;
// anything else 1.
func TestFailErrExits(t *testing.T) {
	t.Parallel()
	gaveUp := waitEnded("the server's images still held by a removal after 10 minutes")
	for err, want := range map[error]int{
		fmt.Errorf("%w: nothing imported", lockGaveUp(gaveUp)):   remote.LockGaveUpExit,
		fmt.Errorf("the import of db completed, but %w", gaveUp): 1,
		lockGaveUp(errors.New("Docker is not answering")):        1,
		fmt.Errorf("%w: nothing imported", errInterrupted):       130,
		cli.UsageError{Flag: "--x", Word: "y"}.Err():             cli.UsageCode,
		errors.New("no"): 1,
	} {
		if got := failErr(err); got != want {
			t.Errorf("%v: %d, want %d", err, got, want)
		}
	}
}

// The scripts' image_lock fails 1 when Docker does not answer a removal's take, as Go's take
// of the same lock (imagesLock.take) does: no wait gave up, so --destroy exits 1, never
// remote.LockGaveUpExit, which says a wait gave up with nothing changed.
func TestDockerDownIsNoLockGiveUp(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	shared := filepath.Join(filepath.Dir(s.root), "bin")
	bin := filepath.Join(t.TempDir(), "bin")
	write(t, filepath.Join(bin, "docker"), "#!/bin/sh\n[ \"$1\" != version ] || exit 1\nexec "+filepath.Join(shared, "docker")+" \"$@\"\n", 0o755)
	out, code := s.run([]string{"PATH=" + bin + ":" + shared + ":/usr/bin:/bin"}, "@prod", "--destroy", "--yes")
	if !strings.Contains(out, "Docker is not answering") {
		t.Fatalf("the destroy did not find Docker down (%d):\n%s", code, out)
	}
	if code == remote.LockGaveUpExit {
		t.Errorf("Docker not answering exits %d, the code for a lock wait that gave up:\n%s", code, out)
	}
}

// A lock's file taken through takeLock (the door's, the project ids', the keys', the setup's
// apply lock) is waited for as boundedWait says, and one its holder removed while it waited (a
// destroy dropping the keys' lock) is taken again where the path is: a lock on a removed file
// is on nothing.
func TestTakeLockOnTheFileThePathNames(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "x.lock")
	held, err := takeLock(context.Background(), path, syscall.LOCK_EX, boundedWait{what: "x"}, report.New(io.Discard, false, 0))
	if err != nil {
		t.Fatal(err)
	}
	said, w := io.Pipe()
	type taken struct {
		l   *pathlock.Lock
		err error
	}
	got := make(chan taken, 1)
	go func() {
		l, err := takeLock(context.Background(), path, syscall.LOCK_EX, boundedWait{what: "another edit", bound: time.Minute}, report.New(w, false, 0))
		w.Close()
		got <- taken{l, err}
	}()
	// Said once it waits, on the file it opened; then its holder removes it.
	lines := bufio.NewScanner(said)
	if !lines.Scan() || lines.Text() != "devopsy: waiting for another edit, up to a minute" {
		t.Fatalf("the wait said %q", lines.Text())
	}
	go func() { _, _ = io.Copy(io.Discard, said) }()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	held.Close()
	select {
	case r := <-got:
		if r.err != nil {
			t.Fatalf("taken after its file's removal: %v", r.err)
		}
		defer r.l.Close()
		now, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if fi, err := r.l.File().Stat(); err != nil || !os.SameFile(fi, now) {
			t.Errorf("the lock taken is not on the file the path names: %v", err)
		}
	case <-time.After(startWait):
		t.Fatal("never taken after its file's removal")
	}
}
