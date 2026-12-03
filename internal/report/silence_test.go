package report

import (
	"bytes"
	"io"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// One silence's lines come at the first duration, then at twice the
// silence each time, the most added at most: 12, 24, 48, 96, then every
// 96 beats.
func TestSilenceSchedule(t *testing.T) {
	t.Parallel()
	for n, want := range []time.Duration{12, 24, 48, 96, 192, 288} {
		if got := silenceDue(n, 12, 96); got != want {
			t.Errorf("line %d of a silence is due at %d beats, want %d", n, got, want)
		}
	}
}

// silenceWords is a test's words for a Silence: the names, then the time.
func silenceWords(from []string, d time.Duration) string {
	return strings.Join(from, " or ") + " for " + Took(d)
}

// What the clock hears and who it names, on a clock the test moves: nothing
// before the first duration, nothing with no session open, a byte on either
// session or a session's opening starts over, the sessions open named in the
// order they opened, a closed one no longer; the line is said as info, its
// words the caller's.
func TestSilenceHeard(t *testing.T) {
	t.Parallel()
	var b bytes.Buffer
	t0 := time.Unix(1_000_000, 0)
	at := t0
	s := newSilence(New(&b, false, 0), 12*time.Second, 96*time.Second, silenceWords, func() time.Time { return at })
	says := func(after time.Duration, want string) {
		t.Helper()
		at = t0.Add(after)
		line, _ := s.due(at)
		if line != "" {
			s.l.Info(line)
		}
		if got := b.String(); got != want {
			t.Errorf("at %s the clock said %q, want %q", after, got, want)
		}
		b.Reset()
	}

	says(time.Hour, "")
	at = t0
	prod := s.Open("prod")
	says(11*time.Second, "")
	says(12*time.Second, "devopsy: prod for 12s\n")
	says(23*time.Second, "")
	says(24*time.Second, "devopsy: prod for 24s\n")
	at = t0.Add(30 * time.Second)
	_, _ = prod.Writer(io.Discard).Write([]byte("x"))
	says(41*time.Second, "")
	says(42*time.Second, "devopsy: prod for 12s\n")
	at = t0.Add(50 * time.Second)
	vm1 := s.Open("vm1:dev")
	says(61*time.Second, "")
	says(62*time.Second, "devopsy: prod or vm1:dev for 12s\n")
	at = t0.Add(70 * time.Second)
	_, _ = vm1.Writer(io.Discard).Write(nil)
	says(81*time.Second, "")
	prod.Close()
	says(82*time.Second, "devopsy: vm1:dev for 12s\n")
	vm1.Close()
	says(time.Hour, "")
}

// lineWriter takes a Silence's lines, holding the first until it is let go.
type lineWriter struct {
	entered, release chan struct{}
	lines, finished  atomic.Int32
}

func (w *lineWriter) Write(p []byte) (int, error) {
	if w.lines.Add(1) == 1 {
		close(w.entered)
		<-w.release
		w.finished.Store(1)
	}
	return len(p), nil
}

// Stop waits for a line being said, and none is said after it returns.
func TestSilenceStop(t *testing.T) {
	t.Parallel()
	w := &lineWriter{entered: make(chan struct{}), release: make(chan struct{})}
	// Every reading an hour later: a line is due whenever the clock looks.
	var hours atomic.Int64
	s := newSilence(New(w, false, 0), time.Second, time.Second, silenceWords, func() time.Time {
		return time.Unix(hours.Add(3600), 0)
	})
	s.Open("prod")
	go s.run()
	<-w.entered
	stopped := make(chan bool)
	go func() {
		s.Stop()
		stopped <- w.finished.Load() == 1
	}()
	for range 100 {
		runtime.Gosched()
	}
	close(w.release)
	if !<-stopped {
		t.Error("Stop returned while a line was being said")
	}
	said := w.lines.Load()
	<-s.ended
	if got := w.lines.Load(); got != said {
		t.Errorf("%d lines said after Stop returned", got-said)
	}
}
