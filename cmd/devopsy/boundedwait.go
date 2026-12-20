package main

import (
	"cmp"
	"context"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hanoii/devopsy-cli/internal/pathlock"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// waitBound is how long a wait goes on unless it says otherwise, as long as the scripts'
// lockWait waits.
const waitBound = 10 * time.Minute

// waitEvery is how often a wait tries again.
const waitEvery = 100 * time.Millisecond

// boundedWait is a wait in Go, announced and bounded, for a lock or anything that ends (a
// restart), said as the scripts' lockWait says theirs: "waiting for <what>, up to <bound>"
// once it has to wait, "done waiting for <what>" with the time it took once it ended, "<what>
// did not end in <bound>" when the bound ends it.
// held, for a what that is the thing locked rather than what holds it, names the holder in
// the first line and makes the last "<what> still held by <held> after <bound>". A zero
// bound is waitBound, a zero every waitEvery. quiet, for a wait that most often ends soon (a
// vet's run), is how long it goes on saying nothing, within its bound. done, for what can say
// it ended (a process waited for), makes the wait try again the moment it is closed, never
// later by every. lock, for a wait on a lock (activity.Locks), names it: its bound ending the
// wait writes a lock-gave-up note first (noteGaveUp), before anything is said or returned, on
// env, the environment the wait is for where its site knows it (an activity line's env), else
// the release this devopsy runs in.
//
// heldBy, where what holds it changes while it waits (the image lock's holders), is held read
// when it is said: the first line, the note and the last.
type boundedWait struct {
	heldBy                func() string
	what, held, lock, env string
	bound, every, quiet   time.Duration
	done                  <-chan struct{}
}

// wait goes through try, which says whether what is waited for is done (a lock taken): at
// once (or within quiet), saying nothing, else
// trying again every so often, saying so through log, until it gets it or the bound or
// ctx ends the wait, as an error. An error of try's ends it as it is.
func (w boundedWait) wait(ctx context.Context, log *report.Logger, try func() (bool, error)) error {
	clock := log.Timer()
	if ok, err := try(); err != nil || ok {
		return err
	}
	bound := w.bound
	if bound == 0 {
		bound = waitBound
	}
	if w.heldBy != nil {
		w.held = w.heldBy()
	}
	start := "waiting for " + w.what
	if w.held != "" {
		start += ", held by " + w.held
	}
	now := time.Now()
	said, deadline := false, now.Add(bound)
	say := func() {
		if !said {
			log.Info(start + ", up to " + boundWords(bound))
			said = true
		}
	}
	if w.quiet <= 0 {
		say()
	}
	speak := now.Add(w.quiet)
	tick := time.NewTicker(cmp.Or(w.every, waitEvery))
	defer tick.Stop()
	done := w.done
	for {
		select {
		case <-ctx.Done():
			// Its context's cancel (a signal, the session gone): an interrupt, never the bound.
			return errInterrupted
		case <-tick.C:
		case <-done:
			// Once: a closed channel is ready for good.
			done = nil
		}
		ok, err := try()
		if err != nil {
			return err
		}
		if ok {
			if said {
				clock.Stop("done waiting for " + w.what)
			}
			return nil
		}
		if time.Now().After(deadline) {
			if w.heldBy != nil {
				w.held = w.heldBy()
			}
			if w.lock != "" {
				noteGaveUp(w.lock, cmp.Or(w.held, w.what), w.env)
			}
			say()
			return w.ended(bound)
		}
		if time.Now().After(speak) {
			say()
		}
	}
}

// sharedBound is one bound for waits made one after another (an ask's side in the door, all of
// which its caller's doorAskWait bounds): each wait through it is bounded by what is left of
// total since the sharedBound was made, so together they never outlast it.
type sharedBound struct{ deadline time.Time }

func newSharedBound(total time.Duration) *sharedBound {
	return &sharedBound{deadline: time.Now().Add(total)}
}

// wait is w's wait, bounded by what is left of b, or w's own bound when it is less (under).
func (b *sharedBound) wait(w boundedWait, ctx context.Context, log *report.Logger, try func() (bool, error)) error {
	return b.under(w).wait(ctx, log, try)
}

// under is w bounded by what is left of b, or by its own bound when it is less (within); w as it
// is for a nil b.
func (b *sharedBound) under(w boundedWait) boundedWait {
	if b != nil {
		w.bound = b.within(cmp.Or(w.bound, waitBound))
	}
	return w
}

// within is the bound of a wait or a run whose own is own (0 for none) under b: the lesser of
// own and what is left of b, rounded for a wait's line to the second from a second up (half a
// second past the bound at most, which doorAskWait's minute covers), else to the millisecond,
// a millisecond at least, since a zero bound is a wait's waitBound and a run's none. A nil b
// leaves own as it is, a request that shares no bound.
func (b *sharedBound) within(own time.Duration) time.Duration {
	if b == nil {
		return own
	}
	left := time.Until(b.deadline)
	if left >= time.Second {
		left = left.Round(time.Second)
	} else {
		left = max(left.Round(time.Millisecond), time.Millisecond)
	}
	if own > 0 && own < left {
		return own
	}
	return left
}

// runCut is the bound of a run of a request's (a vet, a claim's child, a read as the project
// user) and what that run is, in a wait's words: short when the bound is what is left of the
// request's shared bound, less than the run's own or than none, so that the run's end at it is
// the request's time running out, a wait that ran out (ended), never the run's own failure.
type runCut struct {
	what  string
	bound time.Duration
	short bool
	stall error
}

// cut is the runCut of a run, what, whose own bound is own (0 for none), under b (within).
func (b *sharedBound) cut(what string, own time.Duration) runCut {
	bound := b.within(own)
	return runCut{what: what, bound: bound, short: b != nil && (own <= 0 || bound < own)}
}

// runAlone is the runCut of a run bounded by within alone (0 for none), under no request's
// shared bound.
func runAlone(within time.Duration) runCut { return runCut{bound: within} }

// stalls is r with stall its run's end at its own bound (ended), the caller's error for a run
// the door ends for its silence (a registry that answers nothing), which the door tells from
// the run's own failure since it did the killing: a wait that ran out in its chain (waitEnded),
// in the caller's kind (registryRead's, a registry's failure).
func (r runCut) stalls(stall error) runCut {
	r.stall = stall
	return r
}

// ended is the error of a run under r that failed with err, killed saying its bound ended it: a
// wait that ran out (waitEnded) when that bound was the request's time left (short), the
// caller's stall at its own for a run that stalls, else err.
func (r runCut) ended(killed bool, err error) error {
	switch {
	case err == nil || !killed:
		return err
	case r.short:
		return waitEnded(r.what + " did not end in what was left of this check's time (" + boundWords(r.bound) + ")")
	case r.stall != nil:
		return r.stall
	}
	return err
}

// wait waits for c, started, its process group ended once r's bound passed (killGroupAfter),
// and is the wait's error by r (ended).
func (r runCut) wait(c *exec.Cmd) error {
	stop := killGroupAfter(c, r.bound)
	err := c.Wait()
	return r.ended(stop(), err)
}

// waitOr is err when a wait that ran out is in it (waitEnded, for example a run the request's
// time ended, runCut.ended), its words and its kind kept, else other, the caller's own words
// for the run's failure.
func waitOr(err, other error) error {
	if errors.As(err, new(waitEnded)) {
		return err
	}
	return other
}

// takeLock takes path's lock, how (syscall.LOCK_EX or LOCK_SH), through w, said on log, its wait
// ended by ctx's end (errInterrupted): the file made when it is not there, and taken again where
// the path is now when it was removed while w waited (pathlock.Take).
func takeLock(ctx context.Context, path string, how int, w boundedWait, log *report.Logger) (*pathlock.Lock, error) {
	return pathlock.Take(path, w.what, how, w.waiter(ctx, log))
}

// waiter is w as pathlock's wait (pathlock.Take), said on log, ended by ctx's end: its what, else
// the one the lock names.
func (w boundedWait) waiter(ctx context.Context, log *report.Logger) func(what string, try func() (bool, error)) error {
	return func(what string, try func() (bool, error)) error {
		w := w
		w.what = cmp.Or(w.what, what)
		return w.wait(ctx, log, try)
	}
}

// heldSay is what a wait for a lock another's request takes says through, where the door holds
// it: the door's stderr is its caller's own pipe, which the caller may leave unread, and a line
// written there then stops the door with the lock held, and every request that waits on it. What
// the wait says goes on as it comes until the lock is taken (hold), then is held, devopsy's lines
// kept as its own, and goes on, proven as it was said, once the lock is let go (release). The one
// way a wait holds its words: the project's turn (doorLines.take), the live users' list, the uid
// claims' lock, a project's starts' record and its claimed images' record (takeHeldLock).
type heldSay struct {
	mu   sync.Mutex
	log  *report.Logger
	to   report.Prover
	held *report.Held
}

// newHeldSay is a heldSay saying on log, proving through its writer where it proves
// (report.Prover).
func newHeldSay(log *report.Logger) *heldSay {
	h := &heldSay{log: log}
	p, ok := log.Writer().(report.Prover)
	if !ok {
		p = report.Proving(log.Writer(), "")
	}
	h.to = p
	return h
}

func (h *heldSay) Write(p []byte) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.held != nil {
		return h.held.Write(p)
	}
	return h.to.Write(p)
}

func (h *heldSay) Own(text string) bool {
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

// hold holds what is said from now on, until release.
func (h *heldSay) hold() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.held == nil {
		h.held = &report.Held{}
	}
}

// release says what was held, and passes on what is said from now on as it comes.
func (h *heldSay) release() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.held != nil {
		h.held.PassOn(h.to)
		h.held = nil
	}
}

// wait is w's wait through try, said through h, its words held from the moment try takes the
// lock (hold).
func (h *heldSay) wait(ctx context.Context, w boundedWait, try func() (bool, error)) error {
	return w.wait(ctx, h.log.To(h), func() (bool, error) {
		ok, err := try()
		if ok && err == nil {
			h.hold()
		}
		return ok, err
	})
}

// waiter is h.wait as pathlock's wait (boundedWait.waiter): w's what, else the one the lock
// names.
func (h *heldSay) waiter(ctx context.Context, w boundedWait) func(what string, try func() (bool, error)) error {
	return func(what string, try func() (bool, error)) error {
		w := w
		w.what = cmp.Or(w.what, what)
		return h.wait(ctx, w, try)
	}
}

// heldLock is a lock its wait's words are held under (takeHeldLock), said once Close lets it go.
type heldLock struct {
	*pathlock.Lock
	said *heldSay
}

// Close lets the lock go, then says what its wait held.
func (l *heldLock) Close() error {
	err := l.Lock.Close()
	l.said.release()
	return err
}

// takeHeldLock is takeLock for a lock the door takes that another's request takes too: its
// wait's words held once it is taken, and said once it is let go (heldSay, heldLock.Close).
func takeHeldLock(ctx context.Context, path string, how int, w boundedWait, log *report.Logger) (*heldLock, error) {
	h := newHeldSay(log)
	l, err := pathlock.Take(path, w.what, how, h.waiter(ctx, w))
	if err != nil {
		h.release()
		return nil, err
	}
	return &heldLock{Lock: l, said: h}, nil
}

// tryFlock takes f's lock (how, syscall.LOCK_EX or LOCK_SH) if it is free now: false, with no
// error, when another holds it.
func tryFlock(f *os.File, how int) (bool, error) { return pathlock.TryFlock(f, how) }

// ended is the error of a wait its bound ended: a waitEnded (its context's end is
// errInterrupted).
func (w boundedWait) ended(bound time.Duration) error {
	if w.held != "" {
		return waitEnded(w.what + " still held by " + w.held + " after " + boundWords(bound))
	}
	return waitEnded(w.what + " did not end in " + boundWords(bound))
}

// waitEnded is a wait that ended without what it waited for (boundedWait.ended), which a
// caller that stops waiting after one (--gc) tells by errors.As.
type waitEnded string

func (e waitEnded) Error() string { return string(e) }

// boundWords is a bound as a line says it: "a minute", "10 minutes", "30 seconds", else as
// Go writes it.
func boundWords(d time.Duration) string {
	for _, u := range []struct {
		d          time.Duration
		one, other string
	}{{time.Minute, "a minute", "minutes"}, {time.Second, "a second", "seconds"}} {
		if d%u.d == 0 && d > 0 {
			if n := d / u.d; n > 1 {
				return strconv.Itoa(int(n)) + " " + u.other
			}
			return u.one
		}
	}
	return d.String()
}
