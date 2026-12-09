package forward

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

// pipes are a session's two streams: the operator's writes reach the relay, and back.
type pipes struct {
	toRelayR, fromRelayR *io.PipeReader
	toRelayW, fromRelayW *io.PipeWriter
}

func newPipes() *pipes {
	p := &pipes{}
	p.toRelayR, p.toRelayW = io.Pipe()
	p.fromRelayR, p.fromRelayW = io.Pipe()
	return p
}

// forward runs both ends in the test, the relay dialing port, and returns the operator's
// listener's address and the ends' results.
func forward(t *testing.T, port int, beat time.Duration, onReset func(uint32, byte)) (addr string, relayErr, opErr chan error, p *pipes) {
	t.Helper()
	return forwardOp(t, port, beat, Operator{OnReset: onReset})
}

// forwardOp is forward with the operator's callbacks op holds (its listener, beat and
// OnReady the test's).
func forwardOp(t *testing.T, port int, beat time.Duration, op Operator) (addr string, relayErr, opErr chan error, p *pipes) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p = newPipes()
	relayErr, opErr = make(chan error, 1), make(chan error, 1)
	ready := make(chan struct{})
	go func() {
		relayErr <- Relay(p.toRelayR, p.fromRelayW, port, beat, 6)
		p.fromRelayW.Close()
	}()
	go func() {
		op.Listener, op.Beat, op.OnReady = ln, beat, func() { close(ready) }
		opErr <- op.Run(p.fromRelayR, p.toRelayW)
		p.toRelayW.Close()
	}()
	t.Cleanup(func() {
		ln.Close()
		p.toRelayW.Close()
		p.fromRelayW.Close()
	})
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("no ready frame")
	}
	return ln.Addr().String(), relayErr, opErr, p
}

// service listens on the relay's side and hands each connection to serve.
func service(t *testing.T, serve func(*net.TCPConn)) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go serve(c.(*net.TCPConn))
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

// refusingPort is a port of 127.0.0.1 that refuses every connection for the test's life: the
// local port of a connection the test keeps, on which nothing listens. A listener closed to
// free its port left it to the next listen, the forward's own among them, whose relay then
// dialed its own operator's listener, a stream for each connection up to MaxStreams and no
// reset. Linux gives no listen a port a connection holds; a socket bound and never listening
// would hold it too, but macOS drops a connection to one unanswered, where a port only a
// connection holds is refused there too, and its listens get ports in turn, never one just
// given out.
func refusingPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	peer, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { peer.Close() })
	return c.LocalAddr().(*net.TCPAddr).Port
}

func dial(t *testing.T, addr string) *net.TCPConn {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	return c.(*net.TCPConn)
}

func echo(c *net.TCPConn) {
	_, _ = io.Copy(c, c)
	_ = c.CloseWrite()
}

// Streams at once, each larger than a window, so the credit goes round many times, come
// back whole and in order.
func TestForwardCarriesStreams(t *testing.T) {
	t.Parallel()
	addr, _, _, _ := forward(t, service(t, echo), time.Second, nil)
	var wg sync.WaitGroup
	for i := range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c := dial(t, addr)
			want := bytes.Repeat([]byte{byte('a' + i)}, 3*Window+17)
			go func() {
				_, _ = c.Write(want)
				_ = c.CloseWrite()
			}()
			got, err := io.ReadAll(c)
			if err != nil || !bytes.Equal(got, want) {
				t.Errorf("stream %d: %d bytes back of %d, %v", i, len(got), len(want), err)
			}
		}()
	}
	wg.Wait()
}

// Each direction closes on its own, as TCP's: a client's EOF then the service's late answer;
// the service's close first, the client still sending after it; and both at once.
func TestForwardHalfCloses(t *testing.T) {
	t.Parallel()
	t.Run("the client's EOF, then a late answer", func(t *testing.T) {
		t.Parallel()
		addr, _, _, _ := forward(t, service(t, func(c *net.TCPConn) {
			got, _ := io.ReadAll(c)
			_, _ = c.Write([]byte("late:" + string(got)))
			_ = c.CloseWrite()
		}), time.Second, nil)
		c := dial(t, addr)
		_, _ = c.Write([]byte("question"))
		_ = c.CloseWrite()
		if got, err := io.ReadAll(c); string(got) != "late:question" {
			t.Errorf("%q, %v", got, err)
		}
	})
	t.Run("the service's close first, the client sending on", func(t *testing.T) {
		t.Parallel()
		heard := make(chan string, 1)
		addr, _, _, _ := forward(t, service(t, func(c *net.TCPConn) {
			_, _ = c.Write([]byte("bye"))
			_ = c.CloseWrite()
			got, _ := io.ReadAll(c)
			heard <- string(got)
		}), time.Second, nil)
		c := dial(t, addr)
		if got, err := io.ReadAll(c); string(got) != "bye" {
			t.Fatalf("%q, %v", got, err)
		}
		_, _ = c.Write([]byte("after the service's EOF"))
		_ = c.CloseWrite()
		select {
		case got := <-heard:
			if got != "after the service's EOF" {
				t.Errorf("the service heard %q", got)
			}
		case <-time.After(10 * time.Second):
			t.Error("the service heard nothing after its own close")
		}
	})
	t.Run("both", func(t *testing.T) {
		t.Parallel()
		heard := make(chan string, 1)
		addr, _, _, _ := forward(t, service(t, func(c *net.TCPConn) {
			_, _ = c.Write([]byte("from the service"))
			_ = c.CloseWrite()
			got, _ := io.ReadAll(c)
			heard <- string(got)
		}), time.Second, nil)
		c := dial(t, addr)
		_, _ = c.Write([]byte("from the client"))
		_ = c.CloseWrite()
		if got, err := io.ReadAll(c); string(got) != "from the service" {
			t.Errorf("%q, %v", got, err)
		}
		if got := <-heard; got != "from the client" {
			t.Errorf("the service heard %q", got)
		}
	})
}

// A client that stops reading holds only its own stream: another goes on, and the pings
// keep the relay's quiet time from ending it.
func TestForwardStalledReaderHoldsOnlyItsStream(t *testing.T) {
	t.Parallel()
	beat := 20 * time.Millisecond
	port := service(t, func(c *net.TCPConn) {
		var cmd [1]byte
		if _, err := io.ReadFull(c, cmd[:]); err != nil {
			return
		}
		if cmd[0] == 'f' {
			// A flood the client never reads.
			_, _ = c.Write(make([]byte, 4*Window))
			return
		}
		echo(c)
	})
	addr, relayErr, _, _ := forward(t, port, beat, nil)
	stalled := dial(t, addr)
	_, _ = stalled.Write([]byte("f"))
	time.Sleep(10 * beat) // the flood fills the stalled stream's window, past the quiet time
	c := dial(t, addr)
	_, _ = c.Write([]byte("e" + "still here"))
	_ = c.CloseWrite()
	if got, err := io.ReadAll(c); string(got) != "still here" {
		t.Errorf("another stream beside a stalled one: %q, %v", got, err)
	}
	select {
	case err := <-relayErr:
		t.Errorf("the relay ended with a stalled stream: %v", err)
	default:
	}
}

// A port nothing listens on resets the client's stream, said with its reason, and the
// forward goes on.
func TestForwardRefusedStream(t *testing.T) {
	t.Parallel()
	port := refusingPort(t)
	reasons := make(chan byte, 1)
	addr, relayErr, _, _ := forward(t, port, time.Second, func(_ uint32, r byte) { reasons <- r })
	// The reset may reach the client while its dial completes.
	if c, err := net.Dial("tcp", addr); err == nil {
		defer c.Close()
		if _, err := io.ReadAll(c); err == nil {
			t.Error("a refused stream read to a clean EOF, not a reset")
		}
	}
	if r := <-reasons; r != ResetRefused {
		t.Errorf("reason %d (%s)", r, ResetSays(r))
	}
	select {
	case err := <-relayErr:
		t.Errorf("the relay ended on a refused stream: %v", err)
	default:
	}
}

// A stream reset before its socket came (the relay's reset while the operator's open went out,
// the operator's while the relay dialed) resets that socket once it comes: its peer reads a
// reset, as for a stream reset later.
func TestStreamResetBeforeItsSocket(t *testing.T) {
	t.Parallel()
	m := newMux(false, strings.NewReader(""), io.Discard)
	m.mu.Lock()
	s := m.newStream(1)
	m.mu.Unlock()
	s.reset(ResetRefused, false)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	client, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	c, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	s.start(c.(*net.TCPConn))
	_ = client.SetReadDeadline(time.Now().Add(time.Minute))
	if _, err := io.ReadAll(client); err == nil {
		t.Error("its socket read to a clean EOF, not a reset")
	}
}

// The relay ends at its stdin's EOF, and after its quiet time with no frame, counted from
// its start: a session dead before the ready frame ends it too.
func TestRelayEnds(t *testing.T) {
	t.Parallel()
	if err := Relay(strings.NewReader(""), io.Discard, 1, time.Second, 6); err != nil {
		t.Errorf("at EOF: %v", err)
	}
	r, w := io.Pipe()
	defer w.Close()
	start := time.Now()
	if err := Relay(r, io.Discard, 1, 20*time.Millisecond, 3); !errors.Is(err, ErrQuiet) {
		t.Errorf("quiet: %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("quiet after %s", d)
	}
	if err := Relay(r, failWriter{}, 1, time.Second, 6); !errors.Is(err, ErrSessionGone) {
		t.Errorf("its stdout gone: %v", err)
	}
}

// firstOnly takes its first write (the relay's ready) and holds every later one: the
// operator's side reading nothing more, so a stream's credit is what it gave before.
type firstOnly struct {
	mu   sync.Mutex
	n    int
	held <-chan struct{}
}

func (w *firstOnly) Write(b []byte) (int, error) {
	w.mu.Lock()
	w.n++
	first := w.n == 1
	w.mu.Unlock()
	if !first {
		<-w.held
		return 0, io.ErrClosedPipe
	}
	return len(b), nil
}

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func frameBytes(kind byte, id uint32, payload []byte) []byte {
	return appendFrame(nil, kind, id, payload)
}

func window(n uint32) []byte {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], n)
	return b[:]
}

// Every frame is checked as it is read: its kind, its payload's size for that kind, an id on
// a stream's frames and none on the others, a reset's reason.
func TestReadFrame(t *testing.T) {
	t.Parallel()
	ok := [][]byte{
		frameBytes(kindOpen, 1, nil), frameBytes(kindData, 1, []byte("x")), frameBytes(kindData, 1, make([]byte, MaxPayload)),
		frameBytes(kindCloseWrite, 1, nil), frameBytes(kindReset, 1, []byte{ResetOther}), frameBytes(kindWindow, 1, window(5)),
		frameBytes(kindPing, 0, nil), frameBytes(kindReady, 0, nil),
	}
	for _, b := range ok {
		if _, err := readFrame(bufio.NewReader(bytes.NewReader(b)), make([]byte, MaxPayload)); err != nil {
			t.Errorf("% x: %v", b[:headerLen], err)
		}
	}
	bad := map[string][]byte{
		"no kind":             frameBytes(0, 1, nil),
		"an unknown kind":     frameBytes(kindLast+1, 1, nil),
		"empty data":          frameBytes(kindData, 1, nil),
		"data over its cap":   frameBytes(kindData, 1, make([]byte, MaxPayload+1)),
		"an open with bytes":  frameBytes(kindOpen, 1, []byte("x")),
		"a short window":      frameBytes(kindWindow, 1, []byte{1}),
		"a ping on a stream":  frameBytes(kindPing, 3, nil),
		"a ready on a stream": frameBytes(kindReady, 3, nil),
		"data on stream 0":    frameBytes(kindData, 0, []byte("x")),
		"a reset of no cause": frameBytes(kindReset, 1, []byte{9}),
	}
	for name, b := range bad {
		if _, err := readFrame(bufio.NewReader(bytes.NewReader(b)), make([]byte, MaxPayload+1)); !IsProtocolError(err) {
			t.Errorf("%s: %v", name, err)
		}
	}
	cut := frameBytes(kindData, 1, []byte("abc"))
	if _, err := readFrame(bufio.NewReader(bytes.NewReader(cut[:headerLen+1])), make([]byte, MaxPayload)); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("a frame cut short is the session's end: %v", err)
	}
}

// The relay's frames are its target's to forge (it shares the target's processes), so the
// operator's end checks each: nothing before one ready, no second ready, no ping or open of
// the relay's, nothing on a stream it never opened, no data past the window it gave.
func TestOperatorRefusesForgedFrames(t *testing.T) {
	t.Parallel()
	ready := frameBytes(kindReady, 0, nil)
	for name, c := range map[string]struct {
		before []byte // sent before any stream
		stream func(id uint32) []byte
	}{
		"data before ready":       {before: frameBytes(kindData, 1, []byte("x"))},
		"a second ready":          {before: append(append([]byte(nil), ready...), ready...)},
		"a ping from the relay":   {before: append(append([]byte(nil), ready...), frameBytes(kindPing, 0, nil)...)},
		"an open from the relay":  {before: append(append([]byte(nil), ready...), frameBytes(kindOpen, 1, nil)...)},
		"a stream never opened":   {before: append(append([]byte(nil), ready...), frameBytes(kindData, 7, []byte("x"))...)},
		"data past the window":    {before: ready, stream: func(id uint32) []byte { return pastWindow(id) }},
		"a window past the total": {before: ready, stream: func(id uint32) []byte { return frameBytes(kindWindow, id, window(1)) }},
		"data after close-write": {before: ready, stream: func(id uint32) []byte {
			return append(frameBytes(kindCloseWrite, id, nil), frameBytes(kindData, id, []byte("x"))...)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			fromR, fromW := io.Pipe()
			toR, toW := io.Pipe()
			defer fromW.Close()
			defer toR.Close()
			done := make(chan error, 1)
			go func() { done <- Operator{Listener: ln, Beat: time.Hour}.Run(fromR, toW) }()
			go func() {
				_, _ = fromW.Write(c.before)
				if c.stream == nil {
					return
				}
				conn, err := net.Dial("tcp", ln.Addr().String())
				if err != nil {
					return
				}
				defer conn.Close()
				f, err := readFrame(bufio.NewReader(toR), make([]byte, MaxPayload))
				if err != nil || f.kind != kindOpen {
					return
				}
				// Nothing more is read from the operator: its windows wait, so a stream's credit is
				// what it gave before them.
				_, _ = fromW.Write(c.stream(f.id))
				time.Sleep(time.Second)
			}()
			select {
			case err := <-done:
				if !IsProtocolError(err) {
					t.Errorf("%v", err)
				}
			case <-time.After(10 * time.Second):
				t.Error("taken")
			}
		})
	}
}

// The operator sends nothing, pings included, before the relay's ready frame: what goes into
// the session before the relay reads it would reach whatever reads the session's stdin first.
// A connection waiting from the start, and pings due many times over, are its first frames
// once the ready came.
func TestOperatorSilentUntilReady(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	fromR, fromW := io.Pipe()
	toR, toW := io.Pipe()
	defer fromW.Close()
	defer toR.Close()
	go func() { _ = Operator{Listener: ln, Beat: time.Millisecond}.Run(fromR, toW) }()
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	frames := make(chan frame, 8)
	go func() {
		r := bufio.NewReader(toR)
		for {
			f, err := readFrame(r, make([]byte, MaxPayload))
			if err != nil {
				return
			}
			frames <- f
		}
	}()
	select {
	case f := <-frames:
		t.Fatalf("a frame of kind %d before the ready", f.kind)
	case <-time.After(300 * time.Millisecond):
	}
	if _, err := fromW.Write(frameBytes(kindReady, 0, nil)); err != nil {
		t.Fatal(err)
	}
	for {
		select {
		case f := <-frames:
			if f.kind == kindOpen {
				return
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the waiting connection never opened after the ready")
		}
	}
}

// pastWindow is a frame more than twice a stream's window, in data frames: past it even with
// the credit of the one write its reader made before its window frame waited, which may take
// a whole window.
func pastWindow(id uint32) []byte {
	var b []byte
	for left := 2*Window + MaxPayload; left > 0; left -= MaxPayload {
		b = append(b, frameBytes(kindData, id, make([]byte, min(left, MaxPayload)))...)
	}
	return b
}

// The relay checks the operator's frames as well: opens in rising order, no more than
// MaxStreams at once, no ready of the operator's, no data past the window.
func TestRelayRefusesBrokenFrames(t *testing.T) {
	t.Parallel()
	port := service(t, func(c *net.TCPConn) { time.Sleep(5 * time.Second); c.Close() })
	var many []byte
	for i := range MaxStreams + 1 {
		many = append(many, frameBytes(kindOpen, uint32(i+1), nil)...)
	}
	for name, in := range map[string][]byte{
		"an open again":         append(frameBytes(kindOpen, 2, nil), frameBytes(kindOpen, 1, nil)...),
		"too many streams":      many,
		"a ready to the relay":  frameBytes(kindReady, 0, nil),
		"data past the window":  append(frameBytes(kindOpen, 1, nil), pastWindow(1)...),
		"a stream never opened": frameBytes(kindCloseWrite, 4, nil),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if err := Relay(bytes.NewReader(in), &firstOnly{held: t.Context().Done()}, port, time.Hour, 6); !IsProtocolError(err) {
				t.Errorf("%v", err)
			}
		})
	}
}

// The relay counts a stream out of MaxStreams when it reads the frame that ends it, before the
// next, as the operator counts it out when it writes that frame: an honest operator at the
// cap whose client closes as another connects sends the open right behind the close-write, or
// right behind a reset, and the relay takes it, never ending the forward as one stream past
// its cap.
func TestRelayCountsStreamsAsTheOperatorDoes(t *testing.T) {
	t.Parallel()
	// A service that answers nothing and closes at once: the relay's close-write comes first.
	port := service(t, func(c *net.TCPConn) { c.Close() })
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	defer inW.Close()
	done := make(chan error, 1)
	go func() {
		done <- Relay(inR, outW, port, time.Hour, 6)
		outW.Close()
	}()
	closed := make(chan uint32, MaxStreams+1)
	go func() {
		r := bufio.NewReader(outR)
		buf := make([]byte, MaxPayload)
		for {
			f, err := readFrame(r, buf)
			if err != nil {
				return
			}
			if f.kind == kindCloseWrite {
				closed <- f.id
			}
		}
	}()
	var opens []byte
	for id := uint32(1); id <= MaxStreams; id++ {
		opens = append(opens, frameBytes(kindOpen, id, nil)...)
	}
	if _, err := inW.Write(opens); err != nil {
		t.Fatal(err)
	}
	for range MaxStreams {
		select {
		case <-closed:
		case err := <-done:
			t.Fatalf("the relay ended: %v", err)
		case <-time.After(10 * time.Second):
			t.Fatal("no close-write from the relay")
		}
	}
	// What the operator sends once its client of a stream closes, or its socket fails, and
	// another connects: the stream's close-write (the relay's crossed it) or its reset, then
	// the next open. The new stream's close-write (its service closes at once) says the relay
	// took the open.
	for i, end := range [][]byte{frameBytes(kindCloseWrite, 1, nil), frameBytes(kindReset, 2, []byte{ResetOther})} {
		id := uint32(MaxStreams + 1 + i)
		if _, err := inW.Write(append(end, frameBytes(kindOpen, id, nil)...)); err != nil {
			t.Fatalf("the relay stopped reading: %v", err)
		}
		select {
		case got := <-closed:
			if got != id {
				t.Fatalf("a close-write of stream %d, not %d", got, id)
			}
		case err := <-done:
			t.Fatalf("the relay ended on an honest operator's open %d: %v", id, err)
		case <-time.After(10 * time.Second):
			t.Fatalf("no close-write of stream %d", id)
		}
	}
	t.Run("its own end counted out before it can be read", relayCountsOutBeforeItsEndIsRead)
	t.Run("a reset both ends send at once", relayCountsOutAResetBothSend)
}

// heldWrite is the relay's stdout as a pipe is: the bytes of a write are the reader's before
// the write returns to its goroutine. after runs there, with the frame handed over, for the
// close-write of stream 1.
type heldWrite struct{ after func() }

func (w heldWrite) Write(b []byte) (int, error) {
	if len(b) == headerLen && b[0] == kindCloseWrite && binary.BigEndian.Uint32(b[1:5]) == 1 {
		w.after()
	}
	return len(b), nil
}

// relayCountsOutBeforeItsEndIsRead: a stream leaves the relay's count before its close-write
// can be read (under the write lock, before the write), so an operator that reads it, counts
// the stream out and opens the next while the relay's write has not returned yet stays within
// the relay's count.
func relayCountsOutBeforeItsEndIsRead(t *testing.T) {
	t.Parallel()
	accepted := make(chan struct{}, MaxStreams+1)
	port := service(t, func(c *net.TCPConn) {
		accepted <- struct{}{}
		c.Close()
	})
	inR, inW := io.Pipe()
	defer inW.Close()
	done := make(chan error, 1)
	took := make(chan error, 1)
	out := heldWrite{after: func() {
		// The operator's side, having read the close-write of stream 1: the next open.
		if _, err := inW.Write(frameBytes(kindOpen, MaxStreams+1, nil)); err != nil {
			took <- err
			return
		}
		// The relay took it once it dialed for it: the service's connection past MaxStreams.
		for n := 0; n <= MaxStreams; n++ {
			select {
			case <-accepted:
			case err := <-done:
				took <- err
				return
			case <-time.After(10 * time.Second):
				took <- errors.New("no dial for the open")
				return
			}
		}
		took <- nil
	}}
	go func() { done <- Relay(inR, out, port, time.Hour, 6) }()
	var frames []byte
	for id := uint32(1); id <= MaxStreams; id++ {
		frames = append(frames, frameBytes(kindOpen, id, nil)...)
	}
	// The operator's close-write of stream 1, its client done sending.
	frames = append(frames, frameBytes(kindCloseWrite, 1, nil)...)
	if _, err := inW.Write(frames); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-took:
		if err != nil {
			t.Fatalf("the relay ended on an honest operator's open: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the relay never wrote the close-write of stream 1")
	}
}

// Past MaxStreams the operator refuses a connection here, said through OnRefused, and the
// forward goes on: a stream that ends frees its place for the next.
func TestForwardRefusesPastTheCap(t *testing.T) {
	t.Parallel()
	refused := make(chan struct{}, 1)
	addr, _, opErr, _ := forwardOp(t, service(t, echo), time.Second, Operator{OnRefused: func() {
		select {
		case refused <- struct{}{}:
		default:
		}
	}})
	roundTrip := func(c *net.TCPConn) error {
		if _, err := c.Write([]byte("x")); err != nil {
			return err
		}
		_, err := io.ReadFull(c, make([]byte, 1))
		return err
	}
	conns := make([]*net.TCPConn, MaxStreams)
	for i := range conns {
		conns[i] = dial(t, addr)
		if err := roundTrip(conns[i]); err != nil {
			t.Fatalf("connection %d: %v", i, err)
		}
	}
	if err := roundTrip(dial(t, addr)); err == nil {
		t.Error("a connection past the cap carried")
	}
	select {
	case <-refused:
	case <-time.After(10 * time.Second):
		t.Fatal("OnRefused not called")
	}
	_ = conns[0].CloseWrite()
	if _, err := io.ReadAll(conns[0]); err != nil {
		t.Fatal(err)
	}
	// Its place frees once both close-writes crossed, a moment after the client's EOF.
	for deadline := time.Now().Add(10 * time.Second); roundTrip(dial(t, addr)) != nil; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no place after a stream ended")
		}
	}
	select {
	case err := <-opErr:
		t.Fatalf("the forward ended: %v", err)
	default:
	}
}

// relayCountsOutAResetBothSend: a reset the relay reads counts the stream out whatever the
// relay is doing with it, its own reset of it still waiting for the write lock included, as
// the operator counted it out when it wrote its reset.
func relayCountsOutAResetBothSend(t *testing.T) {
	t.Parallel()
	inR, inW := io.Pipe()
	defer inW.Close()
	m := newMux(true, inR, io.Discard)
	m.dial = func() (halfCloser, byte) { return nil, ResetRefused }
	// Another stream's data frame in its write to a slow stdout: every reset waits behind it.
	m.wmu.Lock()
	held := true
	defer func() {
		if held {
			m.wmu.Unlock()
		}
	}()
	served := make(chan error, 1)
	go func() { served <- m.serve() }()
	var opens []byte
	for id := uint32(1); id <= MaxStreams; id++ {
		opens = append(opens, frameBytes(kindOpen, id, nil)...)
	}
	if _, err := inW.Write(opens); err != nil {
		t.Fatal(err)
	}
	// The relay's dial of stream 1 refused: its reset waits for the write lock.
	gone := func() bool {
		m.mu.Lock()
		s := m.streams[1]
		m.mu.Unlock()
		if s == nil {
			return false
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.gone
	}
	for deadline := time.Now().Add(10 * time.Second); !gone(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the relay's stream 1 never reset")
		}
	}
	// The operator's client of stream 1 reset at the same moment: its reset, the stream
	// counted out there, then the open of the next client's stream.
	if _, err := inW.Write(append(frameBytes(kindReset, 1, []byte{ResetOther}), frameBytes(kindOpen, MaxStreams+1, nil)...)); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		select {
		case err := <-served:
			t.Fatalf("the relay ended on an honest operator's open: %v", err)
		default:
		}
		m.mu.Lock()
		took := m.last == MaxStreams+1
		m.mu.Unlock()
		if took {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the relay never read the open")
		}
	}
	held = false
	m.wmu.Unlock()
	inW.Close()
	<-served
}
