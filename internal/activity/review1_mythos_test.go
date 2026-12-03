package activity

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Review round 1 (Mythos), bug: Follow takes a rotation as "the old file read to its end, then
// the new one" only for a rotation it sees while it follows. One that came between the read
// (ReadSince, whose Live it starts from) and its own open finds another inode at the path and
// starts the new file from 0, never reading what was written to the old file past the read's
// end: those lines are in neither the view nor the rows --follow shows after it.
func TestReview1MythosFollowAfterARotationSinceTheRead(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "activity.log")
	appendTo := func(p, s string) {
		t.Helper()
		f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o640)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(s); err != nil {
			t.Fatal(err)
		}
		f.Close()
	}
	line := func(op string) string { return `{"op":"` + op + `","kind":"upload","phase":"note"}` + "\n" }
	appendTo(path, line("0.read"))
	r, err := ReadSince(path, time.Time{})
	if err != nil || len(r.Entries) != 1 {
		t.Fatalf("%v %+v", err, r)
	}
	// Written after the read, then the log rotated, before Follow opens it.
	appendTo(path, line("1.old"))
	if err := os.Rename(path, path+".1"); err != nil {
		t.Fatal(err)
	}
	appendTo(path, line("2.new"))
	var mu sync.Mutex
	var got []string
	seen := func() string {
		mu.Lock()
		defer mu.Unlock()
		return strings.Join(got, " ")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Follow(ctx, path, r.Live, 10*time.Millisecond, func(e Entry) {
			mu.Lock()
			got = append(got, e.Line.Op)
			mu.Unlock()
		})
	}()
	// The new file's line is the last it gives: once it is there, the old file's was due.
	for start := time.Now(); !strings.Contains(seen(), "2.new") && time.Since(start) < 10*time.Second; time.Sleep(10 * time.Millisecond) {
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if seen() != "1.old 2.new" {
		t.Errorf("followed %q, want %q: the line written to the old file after the read is lost", seen(), "1.old 2.new")
	}
}
