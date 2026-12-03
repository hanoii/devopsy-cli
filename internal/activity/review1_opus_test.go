package activity

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"
)

// heldWhileReading is what fn allocates, in bytes.
func heldWhileReading(fn func()) uint64 {
	var a, b runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&a)
	fn()
	runtime.ReadMemStats(&b)
	return b.TotalAlloc - a.TotalAlloc
}

// Review round 1 (Opus), bug: the reader keeps a line's first 64 KiB (maxRead) and drops the
// rest without holding it (readLine), so one line no writer of devopsy's wrote costs only
// itself; readLines, which ReadSince now reads every file through, and Follow read a whole line
// with ReadString before cutting it, so a 32 MiB line (a file filled by mistake, with no
// newline) is held whole in memory, twice over, by --activity on the server.
//
// Not parallel: it measures the process's allocations, which a test beside it would add to.
func TestReview1OpusReaderHoldsNoLongLine(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "activity.log")
	long := bytes.Repeat([]byte("x"), 32<<20)
	ok := `{"t":"2026-12-01T14:02:11.412Z","kind":"upgrade","phase":"end","result":"ok"}` + "\n"
	if err := os.WriteFile(path, append(append([]byte(ok), long...), '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	long = nil
	var r Read
	var err error
	if n := heldWhileReading(func() { r, err = ReadSince(path, time.Time{}) }); n > 8<<20 {
		t.Errorf("ReadSince allocated %d MiB for a file with one line of 32 MiB", n>>20)
	}
	if err != nil || len(r.Entries) != 2 || len(r.Entries[1].Raw) != maxRead {
		t.Errorf("%v: %d entries", err, len(r.Entries))
	}
	// Follow, the same line written past where the read ended.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	got := 0
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = Follow(ctx, path, r.Live, 10*time.Millisecond, func(Entry) { mu.Lock(); got++; mu.Unlock() })
	}()
	n := heldWhileReading(func() {
		if _, err := f.Write(append(bytes.Repeat([]byte("y"), 32<<20), '\n')); err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(ok); err != nil {
			t.Fatal(err)
		}
		for start := time.Now(); time.Since(start) < time.Minute; time.Sleep(10 * time.Millisecond) {
			mu.Lock()
			g := got
			mu.Unlock()
			if g == 2 {
				break
			}
		}
	})
	cancel()
	<-done
	if got != 2 {
		t.Fatalf("Follow passed on %d lines of 2", got)
	}
	// The line written is 32 MiB of the test's own: anything past that is the reader's.
	if n > 40<<20 {
		t.Errorf("Follow allocated %d MiB beyond the line written, for one line of 32 MiB", (n-(32<<20))>>20)
	}
}
