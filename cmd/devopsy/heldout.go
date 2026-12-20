package main

import (
	"cmp"
	"context"
	"io"
	"strings"
	"sync"

	"github.com/hanoii/devopsy-cli/internal/pathlock"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// heldOut is the door's output (runDoor): what the door says, through a logger on it or written
// to it as bytes (a load's output), goes on to the caller's stderr as it comes, and is held while
// the door holds any lock another's request or the deploy user takes (lockHold), said once the
// last of them is let go. The door's stderr is its caller's own pipe: a line written there while
// the caller leaves it unread stops the door with the lock held, and every request waiting on
// it. A wait for a lock under another held one is then said after both, which is accepted.
type heldOut struct {
	mu    sync.Mutex
	to    report.Prover
	say   *report.Logger
	depth int
	held  *report.Held
}

// newHeldOut is a heldOut writing to w, proving through it where it proves (report.Prover),
// what it held said as a logger on w with color says it (report.Logger.PassOn), with no second
// mask or tee: as it would have been said as it came.
func newHeldOut(w io.Writer, color bool) *heldOut {
	p, ok := w.(report.Prover)
	if !ok {
		p = report.Proving(w, "")
	}
	return &heldOut{to: p, say: report.New(w, color, 0)}
}

func (h *heldOut) Write(p []byte) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.held != nil {
		return h.held.Write(p)
	}
	return h.to.Write(p)
}

func (h *heldOut) Own(text string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.held == nil {
		return h.to.Own(text)
	}
	for _, line := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
		h.held.Proven(line)
	}
	return true
}

// hold holds what is said from now on, one lock more held.
func (h *heldOut) hold() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.depth++
	if h.held == nil {
		h.held = &report.Held{}
	}
}

// release lets one lock's hold go, and once none is left says what was held, in order.
func (h *heldOut) release() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.depth--; h.depth > 0 || h.held == nil {
		return
	}
	h.held.PassOn(heldReplay{h})
	h.held = nil
}

// heldReplay is what a heldOut's held words are said through: bytes as they came, devopsy's
// lines through its logger (heldOut.say).
type heldReplay struct{ h *heldOut }

func (r heldReplay) Write(b []byte) (int, error) { return r.h.to.Write(b) }
func (r heldReplay) Own(text string) bool {
	r.h.say.PassOn(text)
	return true
}

// lockHold is one lock's part in the door's held output, where log's writer is the door's
// (heldOut; none elsewhere, the deploy user's own commands saying their waits as they come):
// raised once its lock is taken (wait), lowered once it is let go (let), or as its take waits
// again (a file replaced meanwhile, pathlock.Take), which waits with no lock held.
type lockHold struct {
	out    *heldOut
	raised bool
}

// holdOn is a lockHold on log's writer.
func holdOn(log *report.Logger) *lockHold {
	out, _ := log.Writer().(*heldOut)
	return &lockHold{out: out}
}

// wait is w's wait through try, said on log, its lock's hold raised once try takes it.
func (l *lockHold) wait(ctx context.Context, w boundedWait, log *report.Logger, try func() (bool, error)) error {
	l.let()
	return w.wait(ctx, log, func() (bool, error) {
		ok, err := try()
		if ok && err == nil {
			l.taken()
		}
		return ok, err
	})
}

// taken raises the lock's hold, its lock taken, once.
func (l *lockHold) taken() {
	if l.out != nil && !l.raised {
		l.out.hold()
		l.raised = true
	}
}

// waiter is l.wait as pathlock's wait (boundedWait.waiter): w's what, else the one the lock
// names.
func (l *lockHold) waiter(ctx context.Context, w boundedWait, log *report.Logger) func(what string, try func() (bool, error)) error {
	return func(what string, try func() (bool, error)) error {
		w := w
		w.what = cmp.Or(w.what, what)
		return l.wait(ctx, w, log, try)
	}
}

// let lowers the lock's hold where it raised it.
func (l *lockHold) let() {
	if l.raised {
		l.raised = false
		l.out.release()
	}
}

// heldLock is a lock taken through takeHeldLock, its hold let go once Close lets it go.
type heldLock struct {
	*pathlock.Lock
	hold *lockHold
}

// Close lets the lock go, then its hold.
func (l *heldLock) Close() error {
	err := l.Lock.Close()
	l.hold.let()
	return err
}

// takeHeldLock is takeLock for a lock the door takes that another's request or the deploy user
// takes too: the door's output held while it is held (lockHold).
func takeHeldLock(ctx context.Context, path string, how int, w boundedWait, log *report.Logger) (*heldLock, error) {
	h := holdOn(log)
	l, err := pathlock.Take(path, w.what, how, h.waiter(ctx, w, log))
	if err != nil {
		h.let()
		return nil, err
	}
	return &heldLock{Lock: l, hold: h}, nil
}
