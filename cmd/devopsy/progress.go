package main

import (
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hanoii/devopsy-cli/internal/report"
)

// uploadProgress draws a release's upload on one line of a terminal,
// redrawn in place: the project's bytes read into the tar stream, which
// the upload session takes as it sends them (through a pipe), out of
// total. Never logged: the release log gets done's line.
type uploadProgress struct {
	w     io.Writer // nil: nothing drawn (not a terminal)
	color bool
	// gate is the upload session's GateOpened: the server holds the
	// release lock and reads the project. Until then nothing is drawn,
	// since ssh may be prompting on the terminal, and what is said
	// before it (ssh's own lines, a lock wait) leaves the line to come.
	gate   *atomic.Bool
	total  int64
	start  time.Time
	mu     sync.Mutex
	n      int64
	drawn  time.Time
	active bool
	// first and last are when bytes went in: the summary's time leaves
	// out the server's wait for the release lock before it reads.
	first, last time.Time
}

const progressEvery = 100 * time.Millisecond

func newUploadProgress(w io.Writer, total int64, gate *atomic.Bool) *uploadProgress {
	return &uploadProgress{w: w, color: report.Default().Color(), total: total, start: time.Now(), gate: gate}
}

// add counts n bytes, from Pack's goroutine.
func (p *uploadProgress) add(n int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.n += n
	if p.first.IsZero() {
		p.first = time.Now()
	}
	p.last = time.Now()
	if p.w == nil || !p.gate.Load() || time.Since(p.drawn) < progressEvery {
		return
	}
	p.drawn = time.Now()
	p.active = true
	pct := 100
	if p.total > 0 {
		pct = int(p.n * 100 / p.total)
	}
	line := report.Line(report.InfoLevel, fmt.Sprintf("uploading %s of %s (%d%%), %s/s", humanBytes(p.n), humanBytes(p.total), pct, humanBytes(rate(p.n, time.Since(p.start)))))
	if p.color {
		line = report.PaintOwn(line)
	}
	report.Speak(p.w, "\r\033[K"+line)
}

// clear removes the progress line, so what follows starts on a clean one.
func (p *uploadProgress) clear() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.active {
		report.Speak(p.w, "\r\033[K")
		p.active = false
	}
	p.w = nil
}

// before is w, but the progress line goes for good before anything is
// written to it once the gate opened; what is written before leaves it
// to come.
func (p *uploadProgress) before(w io.Writer) io.Writer {
	return clearingWriter{p, w}
}

type clearingWriter struct {
	p *uploadProgress
	w io.Writer
}

func (c clearingWriter) Write(b []byte) (int, error) {
	if c.p.gate.Load() {
		c.p.clear()
	}
	return c.w.Write(b)
}

// Proven and Relayed take a line the server's devopsy proved (report.Sink) as Write does.
func (c clearingWriter) Proven(line string) {
	if c.p.gate.Load() {
		c.p.clear()
	}
	report.AsSink(c.w).Proven(line)
}

func (c clearingWriter) Relayed(line string) {
	if c.p.gate.Load() {
		c.p.clear()
	}
	report.AsSink(c.w).Relayed(line)
}

// done is the upload's summary line.
func (p *uploadProgress) done(id string) string {
	p.clear()
	p.mu.Lock()
	d := p.last.Sub(p.first)
	p.mu.Unlock()
	return fmt.Sprintf("uploaded %s: %s in %s (%s/s)", id, humanBytes(p.total), report.Took(d), humanBytes(rate(p.total, d)))
}

func rate(n int64, d time.Duration) int64 {
	if d <= 0 {
		return 0
	}
	return int64(float64(n) / d.Seconds())
}

// humanBytes is n in B, kB, MB or GB (powers of 1000, one decimal).
func humanBytes(n int64) string {
	if n < 1000 {
		return fmt.Sprintf("%d B", n)
	}
	f := float64(n)
	for _, unit := range []string{"kB", "MB", "GB"} {
		f /= 1000
		if f < 1000 || unit == "GB" {
			return fmt.Sprintf("%.1f %s", f, unit)
		}
	}
	return ""
}
