// Package forward is --forward's protocol, both of its ends: the operator's devopsy, which
// listens on the operator's loopback, and the relay, which dials the service's port from
// inside the service's network namespace. They talk over one stream each way (the session's
// stdin and stdout), in frames, many TCP streams at once, each with its own window so one
// slow reader never holds up the others or the pings, and each direction closed on its own
// (a half-close), as TCP does.
//
// Each end reads the other's frames as hostile: the relay shares its target's processes,
// which may write into its stdio, so the operator's side checks every frame (its kind, its
// size, a stream it opened, data within the window it gave, one ready) and ends the forward
// on the first that breaks a rule.
//
// Rules: internals/sessions.md.
package forward

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// A frame is a header, its kind (one byte), its stream's id and its payload's length (four
// bytes each, big endian), then the payload.
const headerLen = 9

// The frames' kinds.
const (
	// kindOpen opens a stream, operator to relay, its id above every id opened before.
	kindOpen byte = iota + 1
	// kindData carries 1 to MaxPayload bytes of a stream, within the window its reader gave.
	kindData
	// kindCloseWrite ends one direction of a stream: its sender writes nothing more on it.
	kindCloseWrite
	// kindReset ends a stream in both directions at once, with a reason (Reset*).
	kindReset
	// kindWindow gives a stream's writer back credit, four bytes: what its reader wrote out.
	kindWindow
	// kindPing is the operator's beat, one way, operator to relay: the relay's quiet time.
	kindPing
	// kindReady is the relay's first frame, once: the operator accepts connections from then.
	kindReady
	kindLast = kindReady
)

// The reasons of a reset, its payload's one byte: what the relay's dial or a socket said.
const (
	ResetRefused byte = iota + 1
	ResetUnreachable
	ResetOther
)

// The caps either end holds the other to: a frame's payload, the streams open at once, and a
// stream's window, the bytes its writer may send ahead of its reader's credit.
const (
	MaxPayload = 32 << 10
	MaxStreams = 64
	Window     = 256 << 10
)

// ProtocolError is a frame that breaks the protocol: the forward ends on it.
type ProtocolError struct{ msg string }

func (e *ProtocolError) Error() string { return "forward protocol: " + e.msg }

func protocolErr(format string, a ...any) error {
	return &ProtocolError{fmt.Sprintf(format, a...)}
}

// IsProtocolError says err is a frame that broke the protocol, not the session's end.
func IsProtocolError(err error) bool {
	var p *ProtocolError
	return errors.As(err, &p)
}

type frame struct {
	kind    byte
	id      uint32
	payload []byte
}

// readFrame reads one frame, checking its kind, its id's presence and its payload's size
// for that kind. io.EOF is the stream's end between frames, io.ErrUnexpectedEOF inside one:
// both are the session's end, never a protocol error, a cut session ending anywhere.
func readFrame(r *bufio.Reader, buf []byte) (frame, error) {
	var h [headerLen]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return frame{}, err
	}
	f := frame{kind: h[0], id: binary.BigEndian.Uint32(h[1:5])}
	n := binary.BigEndian.Uint32(h[5:9])
	if f.kind == 0 || f.kind > kindLast {
		return frame{}, protocolErr("a frame of no kind (%d)", f.kind)
	}
	var want uint32
	switch f.kind {
	case kindData:
		if n == 0 || n > MaxPayload {
			return frame{}, protocolErr("a data frame of %d bytes", n)
		}
		want = n
	case kindReset:
		want = 1
	case kindWindow:
		want = 4
	}
	if n != want {
		return frame{}, protocolErr("a frame of kind %d with %d bytes", f.kind, n)
	}
	if global := f.kind == kindPing || f.kind == kindReady; global != (f.id == 0) {
		return frame{}, protocolErr("a frame of kind %d on stream %d", f.kind, f.id)
	}
	if n > 0 {
		f.payload = buf[:n]
		if _, err := io.ReadFull(r, f.payload); err != nil {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return frame{}, err
		}
	}
	if f.kind == kindReset && (f.payload[0] == 0 || f.payload[0] > ResetOther) {
		return frame{}, protocolErr("a reset of no reason (%d)", f.payload[0])
	}
	return f, nil
}

// appendFrame appends a frame's bytes to b.
func appendFrame(b []byte, kind byte, id uint32, payload []byte) []byte {
	var h [headerLen]byte
	h[0] = kind
	binary.BigEndian.PutUint32(h[1:5], id)
	binary.BigEndian.PutUint32(h[5:9], uint32(len(payload)))
	return append(append(b, h[:]...), payload...)
}
