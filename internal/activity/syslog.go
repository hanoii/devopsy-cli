package activity

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"syscall"

	"github.com/hanoii/devopsy-cli/internal/report"
)

// SyslogPath is the system's syslog socket, which a line is copied to (Log.Syslog) under the
// host root of a development build.
const SyslogPath = "/dev/log"

// MaxDatagram caps a line's syslog copy, its header and words included: below the 8096 bytes the
// rsyslog Debian ships keeps of a datagram, so devopsy cuts its words before a daemon cuts its
// JSON. Its JSON never is, being within MaxLine (TestDatagramsFitTheirCap).
const MaxDatagram = 8000

// The severities of a line's copy (syslog's, RFC 5424), its facility user's.
const (
	SeverityErr     = 3
	SeverityWarning = 4
	SeverityInfo    = 6
	facilityUser    = 1
)

// resultSeverity places every result (Results) of an end: an error where something is wrong and
// nothing put it back, a warning where something went back or a step after the switch failed,
// info where nothing changed or all went through (TestEveryResultHasASeverity).
var resultSeverity = map[string]int{
	ResultOK: SeverityInfo, ResultRefused: SeverityInfo, ResultCancelled: SeverityInfo, ResultBusy: SeverityInfo,
	ResultCut: SeverityWarning, ResultRolledBack: SeverityWarning, ResultLiveStepFailed: SeverityWarning,
	ResultFailed: SeverityErr, ResultRolledBackDown: SeverityErr, ResultNoneLive: SeverityErr, ResultLiveServicesDown: SeverityErr,
}

// Severity is l's copy's severity, read from the line as written: its result's, a warning at
// least for a line that says a code for the admin (SaysCode) or stands for lines past a cap
// (not-written), info for anything else.
func Severity(l Line) int {
	s, ok := resultSeverity[l.Result]
	if !ok {
		s = SeverityInfo
	}
	if l.Kind == KindNotWritten || SaysCode(l) {
		s = min(s, SeverityWarning)
	}
	return s
}

// Troubles counts the lines of es that are errors and warnings by their copy's severity
// (Severity), a line that does not parse counted as neither: --server-info's count of a day.
func Troubles(es []Entry) (errs, warns int) {
	for _, e := range es {
		if !e.Parsed {
			continue
		}
		switch Severity(e.Line) {
		case SeverityErr:
			errs++
		case SeverityWarning:
			warns++
		}
	}
	return errs, warns
}

// SaysCode says whether l says a code for the server's admin: an admin-code note, or a door's
// refusal that said one.
func SaysCode(l Line) bool {
	return l.Kind == KindAdminCode || l.Kind == KindDoorRefused && l.Code != ""
}

// unwrittenPrefix starts the words of a deploy user's line's copy the log did not take.
const unwrittenPrefix = "unwritten: "

// Datagram is the syslog copy of b, a line as Encode wrote it (its newline included), sent by
// the process pid: "<PRI>devopsy[<pid>]: <words> <json>", its words the line's msg as the view
// shows it (report.Copyable), behind "unwritten: " where the log did not take it (taken false),
// and its JSON the line as written without its msg, byte for byte, its keys in their order. The
// JSON starts at the datagram's last ` {"t":"`: t is every line's first key, a line holds no
// object within it, and a string's quote is escaped. Words that would take it past MaxDatagram
// are cutWords, whole. nil for bytes that are no line.
func Datagram(b []byte, taken bool, pid int) []byte {
	b = bytes.TrimSuffix(b, []byte{'\n'})
	var l Line
	if json.Unmarshal(b, &l) != nil {
		return nil
	}
	rest, ok := withoutMsg(b)
	if !ok {
		return nil
	}
	sev, prefix := Severity(l), ""
	if !taken {
		sev, prefix = min(sev, SeverityWarning), unwrittenPrefix
	}
	header := fmt.Sprintf("<%d>devopsy[%d]: %s", facilityUser*8+sev, pid, prefix)
	words := report.Copyable(l.Msg)
	if len(header)+len(words)+1+len(rest) > MaxDatagram {
		words = cutWords
	}
	d := make([]byte, 0, len(header)+len(words)+1+len(rest))
	d = append(d, header...)
	d = append(d, words...)
	d = append(d, ' ')
	return append(d, rest...)
}

// msgKey is the msg key as a line holds it: never the first, and inside a string its quotes
// would be escaped.
const msgKey = `,"msg":"`

// withoutMsg is b, a line's JSON, without its msg key and value.
func withoutMsg(b []byte) ([]byte, bool) {
	i := bytes.Index(b, []byte(msgKey))
	if i < 0 {
		return nil, false
	}
	for j := i + len(msgKey); j < len(b); j++ {
		switch b[j] {
		case '\\':
			j++
		case '"':
			return append(b[:i:i], b[j+1:]...), true
		}
	}
	return nil, false
}

// left is what follows a line's write at both of the log's sites (Append, Project.Turn): b, the
// line as written, copied to syslog where g has a socket (Syslog), taken saying whether the file
// took it. Nothing else sends a datagram.
func (g Log) left(b []byte, taken bool) {
	if g.Syslog == "" {
		return
	}
	if d := Datagram(b, taken, os.Getpid()); d != nil {
		sendDatagram(g.Syslog, d)
	}
}

// sendDatagram sends d to the datagram socket at path, once, on a socket of its own with no
// connect and no wait, closed after: a send that fails (no socket, one that takes no datagram,
// nothing listening, a full queue, a path too long for an address) is dropped, with no second
// try, no count and no word. log/syslog dials, waits on a full queue and writes again.
func sendDatagram(path string, d []byte) {
	fd, err := datagramSocket(len(d))
	if err != nil {
		return
	}
	defer syscall.Close(fd)
	_ = syscall.Sendto(fd, d, syscall.MSG_DONTWAIT, &syscall.SockaddrUnix{Name: path})
}

// datagramSocket is a new unix datagram socket, not inherited by a child and never waiting, that
// sends n bytes at once: a system whose default send buffer is smaller (macOS's 2 KiB) has it
// raised.
func datagramSocket(n int) (int, error) {
	syscall.ForkLock.RLock()
	fd, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_DGRAM, 0)
	if err == nil {
		syscall.CloseOnExec(fd)
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return -1, err
	}
	if err := syscall.SetNonblock(fd, true); err != nil {
		syscall.Close(fd)
		return -1, err
	}
	if buf, err := syscall.GetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_SNDBUF); err == nil && buf < 2*n {
		_ = syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_SNDBUF, 2*n)
	}
	return fd, nil
}

// What a look at the syslog socket finds (SyslogState).
const (
	// SyslogCopied: a datagram socket takes the copy.
	SyslogCopied = "copied"
	// SyslogNone: nothing at the path, or a path too long for a socket's address, where nothing
	// can listen.
	SyslogNone = "none"
	// SyslogNoDatagram: a socket that takes no datagram (a stream socket, as some syslog daemons
	// bind).
	SyslogNoDatagram = "no-datagram"
	// SyslogUnheard: a socket there refuses the copy, nothing listening (report.ActivityUncopied).
	SyslogUnheard = "unheard"
	// SyslogOff: the copy is off (activity: syslog: false).
	SyslogOff = "off"
)

// SyslogState is what the socket at path does with a copy, by a datagram socket's connect to it,
// which sends nothing: no line is ever written to probe.
func SyslogState(path string) string {
	fd, err := datagramSocket(0)
	if err != nil {
		return SyslogUnheard
	}
	defer syscall.Close(fd)
	switch err := syscall.Connect(fd, &syscall.SockaddrUnix{Name: path}); {
	case err == nil:
		return SyslogCopied
	case errors.Is(err, syscall.ENOENT), errors.Is(err, syscall.ENOTDIR), errors.Is(err, syscall.EINVAL):
		return SyslogNone
	case errors.Is(err, syscall.EPROTOTYPE):
		return SyslogNoDatagram
	}
	return SyslogUnheard
}
