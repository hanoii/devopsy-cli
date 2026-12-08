package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// An import's spool: stdin read into a file before anything stops, to its end line.

// chunk is a read of a stream: data, or its error.
type chunk struct {
	b   []byte
	err error
}

// newChunks reads r in the background, for spoolUntil and awaitByte:
// one reader for the data and the byte after it.
func newChunks(r io.Reader) <-chan chunk {
	ch := make(chan chunk, 1)
	go func() {
		buf := make([]byte, 32*1024)
		for {
			n, err := r.Read(buf)
			ch <- chunk{append([]byte(nil), buf[:n]...), err}
			if err != nil {
				return
			}
		}
	}()
	return ch
}

// spoolUntil writes what in carries to w: to its end, or with end set to
// the end line, found in the stream, which it takes off; rest is what
// came after it. With quiet, a pause that long is the session gone. An
// end of the stream before the end line is a session cut.
func spoolUntil(in <-chan chunk, w io.Writer, end string, quiet time.Duration) (n int64, rest []byte, err error) {
	var timer *time.Timer
	var fired <-chan time.Time
	if quiet > 0 {
		timer = time.NewTimer(quiet)
		defer timer.Stop()
		fired = timer.C
	}
	var window []byte
	write := func(b []byte) error {
		m, err := w.Write(b)
		n += int64(m)
		return err
	}
	for {
		select {
		case c := <-in:
			window = append(window, c.b...)
			if end != "" {
				if i := bytes.Index(window, []byte(end)); i >= 0 {
					return n, window[i+len(end):], write(window[:i])
				}
				// What cannot be the start of the end line goes.
				if keep := len(end) - 1; len(window) > keep {
					if err := write(window[:len(window)-keep]); err != nil {
						return n, nil, err
					}
					window = window[len(window)-keep:]
				}
			}
			if c.err == io.EOF {
				if end != "" {
					return n, nil, sessionEnded{errors.New("the data stopped before its end (the session was cut)")}
				}
				return n, nil, write(window)
			}
			if c.err != nil {
				return n, nil, fmt.Errorf("reading stdin: %w", c.err)
			}
			if end == "" {
				if err := write(window); err != nil {
					return n, nil, err
				}
				window = window[:0]
			}
			if timer != nil {
				timer.Reset(quiet)
			}
		case <-fired:
			return n, nil, sessionEnded{fmt.Errorf("nothing came for %s, the session is gone", quiet)}
		}
	}
}

// awaitByte waits for a byte from the session after ImportMarker (rest
// is what came after the end line already), up to quiet: none, the
// session's end or an interrupt is no go.
func awaitByte(ctx context.Context, in <-chan chunk, rest []byte, quiet time.Duration) bool {
	if len(rest) > 0 {
		return true
	}
	timer := time.NewTimer(quiet)
	defer timer.Stop()
	select {
	case c := <-in:
		return len(c.b) > 0
	case <-timer.C:
	case <-ctx.Done():
	}
	return false
}

// importSpool is where --import keeps stdin until it is complete: in a
// release, the environment directory's StreamSpool (what a sync uses);
// without a target a temporary file under .devopsy/, which releases
// never upload.
func importSpool(projectDir, name string) (*os.File, error) {
	if cli.InRelease(projectDir) {
		base := filepath.Dir(filepath.Dir(projectDir))
		removeSpools(base, name)
		return os.CreateTemp(base, remote.StreamSpoolPrefix+name+".*")
	}
	return os.CreateTemp(projectDir, remote.StreamSpoolPrefix+name+".*")
}

// removeSpools removes the service's spools in the environment at base:
// one an import or a sync killed outright left (a whole dump), which
// nothing else ever removes. Under the release lock, where none is in
// use.
func removeSpools(base, name string) {
	spools, _ := filepath.Glob(filepath.Join(base, remote.StreamSpoolPrefix+name+".*"))
	for _, f := range spools {
		_ = os.Remove(f)
	}
}
