package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/uids"
)

// Review 4 (Opus) of feat/activity-project-reads.

// A flush before the door exits or execs (flushDoorOut) waits for the line that says what was
// dropped (sayDropped) as for every other queued byte: the queue says it once drained, from its
// writer, so a flush that ends when the queue is empty and nothing is being written ends before
// that line is even queued, and the door's exit then loses the one line that says its output was
// cut.
//
// BUG (review 4, Opus): queuedOut.run calls droppedSaid with q.writing already false and the
// queue empty, so flush returns while the dropped line is still being said.
func TestReview4AFlushWaitsForTheDroppedLine(t *testing.T) {
	t.Parallel()
	r, w := io.Pipe()
	defer r.Close()
	flushed := make(chan struct{})
	var q *queuedOut
	q = newQueuedOut(w, 16, func(n int) {
		// As sayDropped says it: through the door's output again. It waits for the flush that
		// precedes the exit to have returned, a second at most, as a slow logger would.
		select {
		case <-flushed:
		case <-time.After(time.Second):
		}
		fmt.Fprintf(q, "dropped %d\n", n)
	})
	// The first write is taken by the writer, which blocks on the unread pipe; the second is
	// queued; the third passes the cap and is dropped.
	if _, err := q.Write([]byte("0123456789\n")); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(startWait); ; time.Sleep(5 * time.Millisecond) {
		q.mu.Lock()
		taken := q.writing
		q.mu.Unlock()
		if taken {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the writer never took the first write")
		}
	}
	_, _ = q.Write([]byte("abcdefghij\n"))
	_, _ = q.Write([]byte("klmnopqrst\n"))
	// The caller reads everything from now on.
	got := &lockedBuffer{}
	go func() { _, _ = io.Copy(got, r) }()
	ok := q.flush(5 * time.Second)
	// What the caller has read once the flush returned is what reaches it before the door's exit.
	for deadline := time.Now().Add(300 * time.Millisecond); !strings.Contains(got.String(), "dropped 11") && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	at := got.String()
	close(flushed)
	if !ok {
		t.Errorf("the flush with the caller reading said it did not flush")
	}
	if !strings.Contains(at, "dropped 11") {
		t.Errorf("once the flush returned the caller had read %q, without the line saying 11 bytes were dropped: the door's exit loses it", at)
	}
}

// A project user's free (a --destroy's last step) takes a compose name down that still holds
// something, by a child the door waits for: its output goes through the door's queue
// (doorErrs), as every child's the door waits for, so a caller that leaves the door's stderr
// unread never stops the door there, holding the environment's start lock, which the admin's
// destroy of that environment waits on.
//
// BUG (review 4, Opus): free's down child writes its stdout and stderr to os.Stderr itself
// (cmd/devopsy/uids.go), past the queue: with the caller's pipe full the down never ends, and
// the door with it.
//
// Not parallel: it sets PATH (doorFakes), os.Stderr, doorOut and, through the down's check, the
// working directory.
func TestReview4AFreesDownNeverStopsTheDoor(t *testing.T) {
	doorFakes(t)
	dir := t.TempDir()
	tree := filepath.Join(dir, "tree")
	if err := os.MkdirAll(tree, 0o755); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, "root")
	// The environment is gone, its claim still there.
	if _, err := uids.StoreAt(root).Lookup(uids.Owner{Project: "shop", Env: "gone"}); err != nil {
		t.Fatal(err)
	}
	// Docker: a container still under the name, none foreign, and a down that says a lot.
	docker, ran := filepath.Join(dir, "docker"), filepath.Join(dir, "down")
	write(t, docker, `#!/bin/sh
case "$1 $2" in
  "ps -aq") echo c0ffee ;;
  compose*) : >`+ran+`; head -c 262144 /dev/zero | tr '\0' x >&2 ;;
esac
exit 0
`, 0o755)
	side := &doorSide{
		policy:  door.Policy{Project: "shop", User: "devopsy-shop", Space: filepath.Join(dir, "space"), Tree: tree},
		uidRoot: root, real: docker, env: os.Environ(),
	}
	// The door's stderr, its caller's pipe, never read; the door's output queued on it as
	// runDoor has it.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cwd, _ := os.Getwd()
	savedErr, savedOut := os.Stderr, doorOut
	os.Stderr, doorOut = w, newQueuedOut(w, doorOutCap, nil)
	defer func() {
		os.Stderr, doorOut = savedErr, savedOut
		_ = os.Chdir(cwd)
		w.Close()
	}()
	code := make(chan int, 1)
	go func() { code <- side.free(filepath.Join(tree, "gone")) }()
	select {
	case c := <-code:
		if c != 0 {
			t.Errorf("the free of a gone environment exited %d, want 0", c)
		}
		if _, err := os.Stat(ran); err != nil {
			t.Errorf("the free took nothing down: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("the free's down, the door's stderr unread, did not end in 5 seconds")
		// The caller goes: the down's write fails, and the free ends.
		r.Close()
		<-code
		return
	}
	r.Close()
}
