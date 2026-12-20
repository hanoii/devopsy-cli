package main

import (
	"fmt"
	"io"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/hanoii/devopsy-cli/internal/report"
)

// The door's output to its caller (runDoor): its caller's own pipe, which the caller may close or
// leave full and unread. Nothing the door does waits on it: what the door says is queued, in its
// order, and written by a goroutine of its own (queuedOut), so no write stops the door, its
// bounds or its records; a write to a closed pipe is an error the door goes past (SIGPIPE taken,
// takeSIGPIPE). heldOut's holding while a lock of the class is held stays above it.

// doorOutCap is what the door's output queues at most: past it, what the door says is dropped and
// counted, and one line says how much once the caller read the rest.
const doorOutCap = 1 << 20

// doorFlushWait is how long the door waits, before it exits or execs, for its caller to read what
// it queued; it goes on whatever is left then.
const doorFlushWait = 2 * time.Second

// doorOut is the door's queued output, nil outside the door.
var doorOut *queuedOut

// queuedOut writes what it is given to to, in order, from a goroutine of its own, never blocking
// its writer: past doorOutCap queued, what comes is dropped and counted (dropped, said through
// dropped's line once the queue drained), and once a write to to failed (a caller that closed
// its pipe), everything is dropped.
type queuedOut struct {
	mu      sync.Mutex
	more    *sync.Cond
	to      io.Writer
	max     int
	queue   []byte
	writing bool
	dropped int
	broken  bool
	// droppedSaid says that n bytes were dropped, through the door's output again (a logger on
	// it): a line of devopsy's, proven as every other.
	droppedSaid func(n int)
}

// newQueuedOut is a queuedOut on to, queuing max bytes at most, its goroutine started.
func newQueuedOut(to io.Writer, max int, droppedSaid func(n int)) *queuedOut {
	q := &queuedOut{to: to, max: max, droppedSaid: droppedSaid}
	q.more = sync.NewCond(&q.mu)
	go q.run()
	return q
}

func (q *queuedOut) Write(p []byte) (int, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	switch {
	case q.broken:
	case len(q.queue)+len(p) > q.max:
		q.dropped += len(p)
	default:
		q.queue = append(q.queue, p...)
		q.more.Broadcast()
	}
	return len(p), nil
}

// run writes what is queued, as it comes, until the door ends.
func (q *queuedOut) run() {
	q.mu.Lock()
	for {
		for len(q.queue) == 0 {
			q.more.Wait()
		}
		b := q.queue
		q.queue, q.writing = nil, true
		q.mu.Unlock()
		_, err := q.to.Write(b)
		q.mu.Lock()
		q.writing = false
		if err != nil {
			q.broken, q.queue = true, nil
		}
		// Drained with something dropped: said once, the count started again.
		n := 0
		if !q.broken && len(q.queue) == 0 && q.dropped > 0 {
			n, q.dropped = q.dropped, 0
		}
		q.more.Broadcast()
		if n > 0 && q.droppedSaid != nil {
			q.mu.Unlock()
			q.droppedSaid(n)
			q.mu.Lock()
		}
	}
}

// flush waits up to bound for what is queued to be written, and says whether it was: a caller
// that reads none leaves it queued, and the door goes on.
func (q *queuedOut) flush(bound time.Duration) bool {
	deadline := time.Now().Add(bound)
	q.mu.Lock()
	defer q.mu.Unlock()
	for (len(q.queue) > 0 || q.writing) && !q.broken {
		if !time.Now().Before(deadline) {
			return false
		}
		// The writer broadcasts each write's end; a wake-up at the deadline ends a caller that
		// reads nothing.
		t := time.AfterFunc(time.Until(deadline), func() {
			q.mu.Lock()
			q.more.Broadcast()
			q.mu.Unlock()
		})
		q.more.Wait()
		t.Stop()
	}
	return true
}

// queueDoorOut has the door's output, errOut's, queued (queuedOut) and SIGPIPE taken
// (takeSIGPIPE): the door's start, before it says anything.
func queueDoorOut() {
	takeSIGPIPE()
	doorOut = newQueuedOut(os.Stderr, doorOutCap, sayDropped)
	errOut.mu.Lock()
	errOut.w = doorOut
	errOut.mu.Unlock()
}

// doorErrs is where a child the door runs and waits for writes its stderr: the door's queued
// output, after what the door said before it, a caller that reads none stopping neither the
// child nor the door; the caller's stderr itself outside the door.
func doorErrs() io.Writer {
	if doorOut != nil {
		return doorOut
	}
	return os.Stderr
}

// flushDoorOut flushes the door's output before the door exits or execs (doorFlushWait), none
// outside the door.
func flushDoorOut() {
	if doorOut != nil {
		doorOut.flush(doorFlushWait)
	}
}

// takeSIGPIPE has the door take SIGPIPE, caught rather than ignored: a write to a closed pipe on
// its stderr is then an error the door goes past (Go's runtime ends a program on one otherwise),
// and what the door execs (compose) has it at its default again, which an ignored one would not.
func takeSIGPIPE() {
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
}

// sayDropped says that n bytes of the door's output were dropped.
func sayDropped(n int) {
	report.Warn(fmt.Sprintf("%d bytes of the door's output were left out", n), "they were not read in time")
}
