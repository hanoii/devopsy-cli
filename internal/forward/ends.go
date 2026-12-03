package forward

import (
	"errors"
	"io"
	"net"
	"strconv"
	"syscall"
	"time"
)

// DialTimeout bounds the relay's dial of the service's port: a loopback port answers or
// refuses at once, so this is only for a namespace gone strange.
const DialTimeout = 10 * time.Second

// Relay is the relay's end, from inside the service's network namespace: the ready frame
// first, then a stream for each open, dialed to 127.0.0.1:port. It ends nil at the session's
// end (in's EOF), ErrSessionGone when out fails, ErrQuiet after quietBeats beats with no
// frame (counted from its own start, so a session dead before the ready frame ends it too),
// and a *ProtocolError on a frame that breaks the protocol.
func Relay(in io.Reader, out io.Writer, port int, beat time.Duration, quietBeats int) error {
	m := newMux(true, in, out)
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	m.dial = func() (halfCloser, byte) {
		c, err := net.DialTimeout("tcp", addr, DialTimeout)
		if err != nil {
			return nil, dialReason(err)
		}
		return c.(*net.TCPConn), 0
	}
	if err := m.send(kindReady, 0, nil); err != nil {
		return err
	}
	go func() { m.end(m.serve()) }()
	quiet := beat * time.Duration(quietBeats)
	t := time.NewTicker(beat)
	defer t.Stop()
	for {
		select {
		case <-m.done:
			return m.endErr
		case <-t.C:
			if time.Since(time.Unix(0, m.seen.Load())) > quiet {
				m.end(ErrQuiet)
				return ErrQuiet
			}
		}
	}
}

// dialReason is a reset's reason for a failed dial.
func dialReason(err error) byte {
	var ne net.Error
	switch {
	case errors.Is(err, syscall.ECONNREFUSED):
		return ResetRefused
	case errors.Is(err, syscall.EHOSTUNREACH), errors.Is(err, syscall.ENETUNREACH), errors.As(err, &ne) && ne.Timeout():
		return ResetUnreachable
	}
	return ResetOther
}

// ResetSays is a reset's reason in words.
func ResetSays(reason byte) string {
	switch reason {
	case ResetRefused:
		return "refused"
	case ResetUnreachable:
		return "unreachable"
	}
	return "reset"
}

// Operator is the operator's end: Listener's connections, each a stream to the relay, taken
// only once the relay's ready frame came.
type Operator struct {
	Listener net.Listener
	// Beat is how often a ping goes to the relay, which counts its quiet time in it.
	Beat time.Duration
	// OnReady is called once, at the ready frame, before the first connection is taken.
	OnReady func()
	// OnReset is a stream the relay reset: the service refused it, say, or reset it.
	OnReset func(id uint32, reason byte)
	// OnRefused is a local connection refused here, past MaxStreams.
	OnRefused func()
}

// Run carries the forward over fromRelay and toRelay, the session's stdout and stdin, until
// the session ends (nil, fromRelay's EOF), a write to it fails (ErrSessionGone), or a frame
// breaks the protocol (a *ProtocolError). Nothing goes to the relay before its ready frame.
// The caller closes Listener and the session once it returns.
func (o Operator) Run(fromRelay io.Reader, toRelay io.Writer) error {
	m := newMux(false, fromRelay, toRelay)
	m.onReset = o.OnReset
	go func() { m.end(m.serve()) }()
	select {
	case <-m.done:
		return m.endErr
	case <-m.ready:
	}
	if o.OnReady != nil {
		o.OnReady()
	}
	go func() {
		t := time.NewTicker(o.Beat)
		defer t.Stop()
		for {
			select {
			case <-m.done:
				return
			case <-t.C:
				if m.send(kindPing, 0, nil) != nil {
					return
				}
			}
		}
	}()
	go func() {
		// An accept that fails for a while (out of file descriptors) is tried again, slower
		// each time, as net/http does: the forward stays up and takes connections again.
		var backoff time.Duration
		for {
			c, err := o.Listener.Accept()
			if err != nil {
				if errors.Is(err, net.ErrClosed) {
					return
				}
				backoff = min(max(2*backoff, 5*time.Millisecond), time.Second)
				select {
				case <-m.done:
					return
				case <-time.After(backoff):
				}
				continue
			}
			backoff = 0
			select {
			case <-m.done:
				c.Close()
				return
			default:
			}
			hc, ok := c.(halfCloser)
			if !ok {
				c.Close()
				continue
			}
			if err := m.open(hc); err != nil {
				c.Close()
				if errors.Is(err, errTooMany) && o.OnRefused != nil {
					o.OnRefused()
				}
			}
		}
	}()
	<-m.done
	return m.endErr
}
