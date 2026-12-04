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

// Bug (review round 3): Follow ends with an error on the second state a rotation shows for a
// moment, the new log there and not yet the reader's to open (logrotate's create makes it
// root's, mode 0600 at most, then gives it to its owner). The writer waits that state out
// (Log.rotating); the reader waits out only the first one, the log gone (ReadOn, round 1's
// fix), so a poll that lands between logrotate's create and its chown ends --follow with
// "permission denied" instead of going on with the new file.
//
// Follow goes on through it: nothing read while the new log cannot be opened, then the old
// file's last line and the new file's.
func TestFollowThroughANewLogNotYetTheReaders(t *testing.T) {
	t.Parallel()
	if os.Getuid() == 0 {
		t.Skip("root opens a file whatever its mode")
	}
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
	// The rotation, stopped where logrotate's create leaves the new log for a moment: the old
	// file moved, a line written to it by a writer that had it open, the new one there, empty
	// and no one's to open.
	if err := os.Rename(path, path+".1"); err != nil {
		t.Fatal(err)
	}
	appendTo(path+".1", line("1.old"))
	if err := os.WriteFile(path, nil, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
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
	// Its polls of that state: an end here is the bug, and nothing else is waited for.
	select {
	case err := <-done:
		t.Fatalf("Follow ended on a new log not yet the reader's to open, as a rotation leaves it for a moment: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	// The log given to its owner, and written.
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	appendTo(path, line("2.new"))
	for start := time.Now(); !strings.Contains(seen(), "2.new") && time.Since(start) < 10*time.Second; time.Sleep(10 * time.Millisecond) {
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if seen() != "1.old 2.new" {
		t.Errorf("followed %q, want %q", seen(), "1.old 2.new")
	}
}
