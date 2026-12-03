package main

import (
	"os"
	"os/signal"
	"time"

	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// silenceSays is the line a runner's clock says once nothing came from the sessions open on
// it, each named by its address as typed (from), for d: what devopsy saw, and nothing of what
// the server does or what a Ctrl-C would do, which it sees neither of.
func silenceSays(from []string, d time.Duration) string {
	at := make([]string, len(from))
	for i, f := range from {
		at[i] = "@" + f
	}
	return "nothing came from " + report.JoinOr(at) + " for " + report.Took(d)
}

// newSilence is a runner's clock for its live sessions (remote.Call's Silence), in the
// session's beats (remote.SilenceBeats, remote.SilenceMostBeats). Said through
// report.Default(), never a log's tee: the session's log ends at the switch, and its lines'
// times show a silence already.
func newSilence() *report.Silence {
	beat := remote.HeartbeatEvery()
	return report.Default().Silence(remote.SilenceBeats*beat, remote.SilenceMostBeats*beat, silenceSays)
}

// interrupts is a runner's interrupt signals (interruptSignals), each stopping silence (when
// there is one) for good before it is passed on: the interrupt's own lines take over from
// there. taken closes once the runner took the first one (remote.Call's Interrupted). Its
// func stops them.
func interrupts(silence *report.Silence) (sigs <-chan os.Signal, taken <-chan struct{}, stop func()) {
	in := make(chan os.Signal, 1)
	signal.Notify(in, interruptSignals()...)
	done := make(chan struct{})
	stopClock := func() {}
	if silence != nil {
		stopClock = silence.Stop
	}
	sigs, taken = relayInterrupts(in, done, stopClock)
	return sigs, taken, func() {
		signal.Stop(in)
		close(done)
	}
}

// relayInterrupts passes on each signal from in once stop returned, until done; taken closes
// once the first was taken.
func relayInterrupts(in <-chan os.Signal, done <-chan struct{}, stop func()) (<-chan os.Signal, <-chan struct{}) {
	out := make(chan os.Signal)
	taken := make(chan struct{})
	go func() {
		first := true
		for {
			select {
			case sig := <-in:
				stop()
				select {
				case out <- sig:
					if first {
						first = false
						close(taken)
					}
				case <-done:
					return
				}
			case <-done:
				return
			}
		}
	}()
	return out, taken
}
