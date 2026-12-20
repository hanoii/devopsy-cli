package main

import (
	"bytes"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

// The door's output never stops the door (queuedOut): with its caller reading nothing, every
// write returns at once, what passes the cap is dropped and counted, and a flush gives up at its
// bound; once the caller reads, what was queued comes in order, then one line of what was
// dropped; once the caller closes its end, everything is dropped and a flush ends at once.
func TestDoorOutputNeverStopsTheDoor(t *testing.T) {
	t.Parallel()
	r, w := io.Pipe()
	var mu sync.Mutex
	var dropped []int
	q := newQueuedOut(w, 64, func(n int) {
		mu.Lock()
		dropped = append(dropped, n)
		mu.Unlock()
	})
	start := time.Now()
	// The first write is taken by the writer at once, which then blocks on the unread pipe.
	for _, s := range []string{"first\n", strings.Repeat("a", 40) + "\n", strings.Repeat("b", 30) + "\n", "c\n"} {
		if n, err := q.Write([]byte(s)); n != len(s) || err != nil {
			t.Fatalf("a write to the door's output returned %d, %v, want %d, nil", n, err, len(s))
		}
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("writes with the caller reading nothing took %s, want no wait", took)
	}
	start = time.Now()
	if q.flush(200 * time.Millisecond) {
		t.Errorf("a flush with the caller reading nothing said it flushed")
	}
	if took := time.Since(start); took < 200*time.Millisecond || took > 5*time.Second {
		t.Errorf("a flush with the caller reading nothing took %s, want its bound, 200ms", took)
	}
	got := make(chan string)
	go func() {
		var b bytes.Buffer
		buf := make([]byte, 16)
		for !strings.Contains(b.String(), "c\n") {
			n, err := r.Read(buf)
			b.Write(buf[:n])
			if err != nil {
				break
			}
		}
		got <- b.String()
	}()
	select {
	case s := <-got:
		// The b line passed the cap with the a line queued, and was dropped: 31 bytes.
		if want := "first\n" + strings.Repeat("a", 40) + "\nc\n"; s != want {
			t.Errorf("the caller read %q, want %q", s, want)
		}
	case <-time.After(startWait):
		t.Fatal("the caller never read what the door queued")
	}
	if !q.flush(startWait) {
		t.Fatal("a flush with the caller reading said it did not flush")
	}
	mu.Lock()
	if len(dropped) != 1 || dropped[0] != 31 {
		t.Errorf("the dropped bytes said were %v, want one line of 31", dropped)
	}
	mu.Unlock()
	// The caller closes its end: the next write fails in the writer, and nothing is queued again.
	_ = r.Close()
	_, _ = q.Write([]byte("lost\n"))
	start = time.Now()
	q.flush(startWait)
	_, _ = q.Write([]byte("lost too\n"))
	if !q.flush(time.Second) || time.Since(start) > 5*time.Second {
		t.Errorf("a flush once the caller closed its end did not end at once")
	}
	q.mu.Lock()
	if !q.broken || len(q.queue) != 0 {
		t.Errorf("once the caller closed its end the door's output kept %q, want it broken and empty", q.queue)
	}
	q.mu.Unlock()
}

// A vet's held words stop at what the door reads of its output (vetMaxOut), and the vet is
// never stopped by them: a write past it is taken whole and kept in part.
func TestVetsWordsAreHeldUpToTheirCap(t *testing.T) {
	t.Parallel()
	b := headBuffer{max: 8}
	for _, s := range []string{"abcde", "fghij", "klm"} {
		if n, err := b.Write([]byte(s)); n != len(s) || err != nil {
			t.Fatalf("a write of %q returned %d, %v", s, n, err)
		}
	}
	if b.String() != "abcdefgh" {
		t.Errorf("the vet's held words are %q, want the first 8 bytes, abcdefgh", b.String())
	}
}
