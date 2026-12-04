package remote

import (
	"io"
	"os"
	"os/exec"
	"sync"
	"time"
)

// OutputWait is how long a NoInterrupt session's output stream may stay silent past its ssh's
// end before it is cut: what holds it then is another process's (a ControlMaster's, a proxy's
// that inherited the ignored signals), which writes nothing more of the session's.
var OutputWait = 250 * time.Millisecond

// runDrained runs cmd with its stdin, stdout and stderr pipes of devopsy's own, copied here
// rather than by exec, so that Wait returns at ssh's end, which it returns (ended), and an
// output stream still held past it is cut once nothing came from it for OutputWait, a write
// of devopsy's still under way (a slow terminal, a slow reader) never counted as silence. A
// stream cut so is no error; a write that fails is, as exec has it, the process's own error
// first.
func runDrained(cmd *exec.Cmd) (ended time.Time, err error) {
	var closeAfterStart, closeAfterWait []io.Closer
	defer func() {
		for _, c := range closeAfterStart {
			_ = c.Close()
		}
	}()
	if src := cmd.Stdin; src != nil {
		if _, ok := src.(*os.File); !ok {
			r, w, err := os.Pipe()
			if err != nil {
				return time.Time{}, err
			}
			closeAfterStart = append(closeAfterStart, r)
			closeAfterWait = append(closeAfterWait, w)
			cmd.Stdin = r
			// Ends at src's end, or at its first write once the session is gone.
			go func() {
				_, _ = io.Copy(w, src)
				_ = w.Close()
			}()
		}
	}
	var pipes []*drainedPipe
	out := func(dst io.Writer) (io.Writer, error) {
		if _, ok := dst.(*os.File); ok || dst == nil {
			return dst, nil
		}
		p, err := newDrainedPipe(dst)
		if err != nil {
			return nil, err
		}
		pipes = append(pipes, p)
		closeAfterStart = append(closeAfterStart, p.w)
		return p.w, nil
	}
	same := sameWriter(cmd.Stdout, cmd.Stderr)
	if cmd.Stdout, err = out(cmd.Stdout); err != nil {
		return time.Time{}, err
	}
	if same {
		// One pipe, one writer at a time, as exec has it.
		cmd.Stderr = cmd.Stdout
	} else if cmd.Stderr, err = out(cmd.Stderr); err != nil {
		return time.Time{}, err
	}
	if err := cmd.Start(); err != nil {
		for _, p := range pipes {
			_ = p.r.Close()
		}
		for _, c := range closeAfterWait {
			_ = c.Close()
		}
		return time.Time{}, err
	}
	for _, c := range closeAfterStart {
		_ = c.Close()
	}
	closeAfterStart = nil
	err = cmd.Wait()
	ended = time.Now()
	for _, c := range closeAfterWait {
		_ = c.Close()
	}
	var wg sync.WaitGroup
	for _, p := range pipes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p.drain(ended)
		}()
	}
	wg.Wait()
	for _, p := range pipes {
		if err == nil {
			err = p.err
		}
	}
	return ended, err
}

// drainedPipe is an output stream of a session, copied to its writer as it comes.
type drainedPipe struct {
	r, w *os.File
	done chan struct{}
	mu   sync.Mutex
	busy bool      // a write to the writer under way
	last time.Time // the last write's end
	err  error     // the writer's, which ends the copy
}

func newDrainedPipe(dst io.Writer) (*drainedPipe, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	p := &drainedPipe{r: r, w: w, done: make(chan struct{})}
	go func() {
		defer close(p.done)
		// Closed once the copy ends, a writer's failure included: the session's next write
		// fails rather than waiting on a pipe nobody reads.
		defer r.Close()
		buf := make([]byte, 32*1024)
		for {
			n, rerr := r.Read(buf)
			if n > 0 {
				p.mu.Lock()
				p.busy = true
				p.mu.Unlock()
				_, werr := dst.Write(buf[:n])
				p.mu.Lock()
				p.busy, p.last = false, time.Now()
				if werr != nil {
					p.err = werr
				}
				p.mu.Unlock()
				if werr != nil {
					return
				}
			}
			if rerr != nil {
				return
			}
		}
	}()
	return p, nil
}

// drain waits for the stream's end past ssh's (ended), cutting it once it was silent for
// OutputWait, no write under way.
func (p *drainedPipe) drain(ended time.Time) {
	for {
		p.mu.Lock()
		busy, last := p.busy, p.last
		p.mu.Unlock()
		quiet := ended
		if last.After(quiet) {
			quiet = last
		}
		left := OutputWait - time.Since(quiet)
		if busy {
			left = OutputWait
		}
		if left <= 0 {
			_ = p.r.Close()
			<-p.done
			return
		}
		select {
		case <-p.done:
			return
		case <-time.After(left):
		}
	}
}

// sameWriter is whether a and b are one writer, as exec tells it: one pipe then carries both.
func sameWriter(a, b io.Writer) (same bool) {
	defer func() {
		if recover() != nil {
			same = false
		}
	}()
	return a != nil && a == b
}
