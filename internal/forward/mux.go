package forward

import (
	"bufio"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// ErrQuiet is the relay's quiet time passed with no frame: the session is gone, silently.
var ErrQuiet = errors.New("forward: no frame for the quiet time")

// ErrSessionGone is a write to the other end failing: the session is gone.
var ErrSessionGone = errors.New("forward: the session is gone")

// halfCloser is a stream's local socket: a TCP connection, closed one direction at a time.
type halfCloser interface {
	net.Conn
	CloseWrite() error
}

// mux is one end of the protocol: its streams, by id, each between a local socket and the
// frames. The relay's end (relay) takes opens and pings, the operator's opens streams and
// takes one ready; both carry data, close-writes, resets and windows the same way.
type mux struct {
	relay bool
	r     *bufio.Reader

	wmu  sync.Mutex
	w    io.Writer
	wbuf []byte

	mu      sync.Mutex
	streams map[uint32]*stream
	last    uint32 // the highest id opened, every id up to it opened once
	// slots are the streams counted against MaxStreams: a stream leaves the count once its
	// ends crossed (stream.crossed), the same moment on both sides of the pipe, never when
	// its socket is done here, which the other end cannot see.
	slots int

	// dial is the relay's: a socket to the service's port, or the reason of a reset.
	dial func() (halfCloser, byte)
	// onReset is the operator's: a stream the relay reset, with its reason.
	onReset func(id uint32, reason byte)

	ready     chan struct{}
	readySeen bool
	seen      atomic.Int64 // when the last frame came, unix nanoseconds

	done    chan struct{}
	endOnce sync.Once
	endErr  error
}

func newMux(relay bool, r io.Reader, w io.Writer) *mux {
	m := &mux{relay: relay, r: bufio.NewReaderSize(r, 64<<10), w: w, streams: map[uint32]*stream{},
		ready: make(chan struct{}), done: make(chan struct{})}
	m.seen.Store(time.Now().UnixNano())
	return m
}

// send writes one frame, whole: a failed write is the session gone, which ends the mux.
func (m *mux) send(kind byte, id uint32, payload []byte) error {
	return m.sendEnding(nil, kind, id, payload)
}

// sendEnding is send, and with s, the frame ends s's sending (a close-write or a reset): s
// leaves the count under the write lock, before the frame is written (the other end may read
// it before the write returns) and before any frame after it, so neither end counts more than
// the other when it reads or writes a later open. A failed write ends the mux anyway.
func (m *mux) sendEnding(s *stream, kind byte, id uint32, payload []byte) error {
	m.wmu.Lock()
	defer m.wmu.Unlock()
	if s != nil {
		s.crossed(true, kind == kindReset)
	}
	m.wbuf = appendFrame(m.wbuf[:0], kind, id, payload)
	if _, err := m.w.Write(m.wbuf); err != nil {
		m.end(ErrSessionGone)
		return ErrSessionGone
	}
	return nil
}

// end ends the mux once, with why (nil for the session's end), closing every stream's socket.
func (m *mux) end(err error) {
	m.endOnce.Do(func() {
		m.endErr = err
		m.mu.Lock()
		streams := make([]*stream, 0, len(m.streams))
		for _, s := range m.streams {
			streams = append(streams, s)
		}
		m.mu.Unlock()
		for _, s := range streams {
			s.reset(0, false)
		}
		close(m.done)
	})
}

// serve reads frames until the session ends (nil), a frame breaks the protocol, or the mux
// ends otherwise.
func (m *mux) serve() error {
	buf := make([]byte, MaxPayload)
	for {
		f, err := readFrame(m.r, buf)
		if err != nil {
			// Anything but a protocol error is the session's end (EOF, a read failing).
			if IsProtocolError(err) {
				return err
			}
			return nil
		}
		m.seen.Store(time.Now().UnixNano())
		if err := m.handle(f); err != nil {
			return err
		}
	}
}

func (m *mux) handle(f frame) error {
	if f.kind == kindReady {
		if m.relay {
			return protocolErr("a ready frame to the relay")
		}
		if m.readySeen {
			return protocolErr("a second ready frame")
		}
		m.readySeen = true
		close(m.ready)
		return nil
	}
	if !m.relay && !m.readySeen {
		return protocolErr("a frame of kind %d before the ready frame", f.kind)
	}
	switch f.kind {
	case kindPing:
		if !m.relay {
			return protocolErr("a ping from the relay")
		}
		return nil
	case kindOpen:
		if !m.relay {
			return protocolErr("an open from the relay")
		}
		m.mu.Lock()
		if f.id <= m.last {
			m.mu.Unlock()
			return protocolErr("stream %d opened again", f.id)
		}
		if m.slots >= MaxStreams {
			m.mu.Unlock()
			return protocolErr("more than %d streams", MaxStreams)
		}
		m.last = f.id
		s := m.newStream(f.id)
		m.mu.Unlock()
		go func() {
			conn, reason := m.dial()
			if conn == nil {
				s.reset(reason, true)
				return
			}
			s.start(conn)
		}()
		return nil
	}
	m.mu.Lock()
	if f.id > m.last {
		m.mu.Unlock()
		return protocolErr("a frame for stream %d, never opened", f.id)
	}
	s := m.streams[f.id]
	m.mu.Unlock()
	if s == nil {
		// A stream closed here: what the other end sent before it knew.
		return nil
	}
	switch f.kind {
	case kindData:
		s.mu.Lock()
		defer s.mu.Unlock()
		switch {
		case s.gone:
			return nil
		case s.peerClosed:
			return protocolErr("data on stream %d after its close-write", f.id)
		case len(f.payload) > s.recvCredit:
			return protocolErr("data on stream %d past its window", f.id)
		}
		s.recvCredit -= len(f.payload)
		s.queue = append(s.queue, f.payload...)
		s.cond.Broadcast()
	case kindCloseWrite:
		s.mu.Lock()
		if s.peerClosed {
			s.mu.Unlock()
			return protocolErr("a second close-write on stream %d", f.id)
		}
		s.peerClosed = true
		s.cond.Broadcast()
		s.mu.Unlock()
		// Counted out here, before the next frame is read: an open behind it on the pipe.
		s.crossed(false, true)
	case kindReset:
		// Counted out here whatever this end does with the stream (its own reset may still wait
		// for the write lock): the other end counted it out when it wrote this one. A stream this
		// end had reset already is no news.
		s.mu.Lock()
		known := s.gone
		s.mu.Unlock()
		s.crossed(true, true)
		s.reset(0, false)
		if !known && m.onReset != nil {
			m.onReset(f.id, f.payload[0])
		}
	case kindWindow:
		n := int(binary.BigEndian.Uint32(f.payload))
		s.mu.Lock()
		defer s.mu.Unlock()
		if n == 0 || s.sendCredit+n > Window {
			return protocolErr("a window of %d on stream %d", n, f.id)
		}
		s.sendCredit += n
		s.cond.Broadcast()
	}
	return nil
}

// newStream registers stream id and counts it, m.mu held.
func (m *mux) newStream(id uint32) *stream {
	s := &stream{m: m, id: id, recvCredit: Window, sendCredit: Window, counted: true}
	s.cond = sync.NewCond(&s.mu)
	m.streams[id] = s
	m.slots++
	return s
}

// open is the operator's: a new stream for a local connection, refused past MaxStreams.
func (m *mux) open(conn halfCloser) error {
	m.mu.Lock()
	if m.slots >= MaxStreams {
		m.mu.Unlock()
		return errTooMany
	}
	m.last++
	s := m.newStream(m.last)
	m.mu.Unlock()
	if err := m.send(kindOpen, s.id, nil); err != nil {
		s.reset(0, false)
		return err
	}
	s.start(conn)
	return nil
}

var errTooMany = errors.New("too many connections at once")

// remove forgets s, and counts it out if its ends had not crossed (the mux's end, a reset
// whose frame never went).
func (s *stream) remove() {
	s.crossed(true, true)
	s.m.mu.Lock()
	delete(s.m.streams, s.id)
	s.m.mu.Unlock()
}

// stream is one TCP stream between its local socket and the frames: what the socket reads
// goes out as data within the credit the other end gave (sendCredit), and the data that comes
// in waits in queue for the socket, the other end never sending more than recvCredit.
type stream struct {
	m    *mux
	id   uint32
	mu   sync.Mutex
	cond *sync.Cond
	conn halfCloser // nil until the relay's dial answered

	// queue is what came in for the socket, in one buffer: never more than Window bytes,
	// however small the frames.
	queue      []byte
	recvCredit int
	sendCredit int
	peerClosed bool // the other end's close-write came
	readDone   bool // the socket's EOF, said with a close-write
	writeDone  bool // the socket's write side closed after the other end's close-write
	gone       bool // reset, or both directions done
	// sentEnd and recvEnd are this end's close-write or reset sent and the other's read;
	// counted, whether it still holds one of the mux's slots.
	sentEnd, recvEnd, counted bool
}

// crossed records an end sent and an end read, and counts the stream out once both are.
func (s *stream) crossed(sent, recv bool) {
	s.mu.Lock()
	s.sentEnd = s.sentEnd || sent
	s.recvEnd = s.recvEnd || recv
	free := s.counted && s.sentEnd && s.recvEnd
	if free {
		s.counted = false
	}
	s.mu.Unlock()
	if free {
		s.m.mu.Lock()
		s.m.slots--
		s.m.mu.Unlock()
	}
}

func (s *stream) start(conn halfCloser) {
	s.mu.Lock()
	if s.gone {
		// Reset before its socket came (the relay's reset while the operator's open went out,
		// the operator's while the relay dialed): the socket is reset too, never ended cleanly.
		s.mu.Unlock()
		abort(conn)
		return
	}
	s.conn = conn
	s.mu.Unlock()
	go s.pumpOut()
	go s.pumpIn()
}

// pumpOut sends what the socket reads, waiting for credit, then the socket's EOF as a
// close-write.
func (s *stream) pumpOut() {
	buf := make([]byte, MaxPayload)
	for {
		s.mu.Lock()
		for s.sendCredit == 0 && !s.gone {
			s.cond.Wait()
		}
		if s.gone {
			s.mu.Unlock()
			return
		}
		n := min(len(buf), s.sendCredit)
		s.mu.Unlock()
		k, err := s.conn.Read(buf[:n])
		if k > 0 {
			s.mu.Lock()
			gone := s.gone
			s.sendCredit -= k
			s.mu.Unlock()
			if gone || s.m.send(kindData, s.id, buf[:k]) != nil {
				return
			}
		}
		if err == io.EOF {
			if s.m.sendEnding(s, kindCloseWrite, s.id, nil) != nil {
				return
			}
			s.mu.Lock()
			s.readDone = true
			s.mu.Unlock()
			s.maybeDone()
			return
		}
		if err != nil {
			s.reset(ResetOther, true)
			return
		}
	}
}

// pumpIn writes what came in to the socket, giving its credit back as it goes, then closes
// the socket's write side once the other end's close-write came and all before it is out.
func (s *stream) pumpIn() {
	for {
		s.mu.Lock()
		for len(s.queue) == 0 && !s.peerClosed && !s.gone {
			s.cond.Wait()
		}
		if s.gone {
			s.mu.Unlock()
			return
		}
		if len(s.queue) == 0 {
			s.mu.Unlock()
			_ = s.conn.CloseWrite()
			s.mu.Lock()
			s.writeDone = true
			s.mu.Unlock()
			s.maybeDone()
			return
		}
		b := s.queue
		s.queue = nil
		s.mu.Unlock()
		if _, err := s.conn.Write(b); err != nil {
			s.reset(ResetOther, true)
			return
		}
		s.mu.Lock()
		gone := s.gone
		s.recvCredit += len(b)
		s.mu.Unlock()
		if gone {
			return
		}
		var credit [4]byte
		binary.BigEndian.PutUint32(credit[:], uint32(len(b)))
		if s.m.send(kindWindow, s.id, credit[:]) != nil {
			return
		}
	}
}

// maybeDone closes the stream once both directions are done.
func (s *stream) maybeDone() {
	s.mu.Lock()
	if s.gone || !s.readDone || !s.writeDone {
		s.mu.Unlock()
		return
	}
	s.gone = true
	s.cond.Broadcast()
	conn := s.conn
	s.mu.Unlock()
	conn.Close()
	s.remove()
}

// abort closes conn with no linger: its peer reads a reset, never a clean end.
func abort(conn halfCloser) {
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetLinger(0)
	}
	conn.Close()
}

// reset ends the stream in both directions, its socket reset (no linger), and with send
// tells the other end why.
func (s *stream) reset(reason byte, send bool) {
	s.mu.Lock()
	if s.gone {
		s.mu.Unlock()
		return
	}
	s.gone = true
	s.queue = nil
	s.cond.Broadcast()
	conn := s.conn
	s.mu.Unlock()
	if conn != nil {
		abort(conn)
	}
	// The reset goes before the stream leaves the count: the other end counts it out when it
	// reads it.
	if send {
		_ = s.m.sendEnding(s, kindReset, s.id, []byte{reason})
	}
	s.remove()
}
