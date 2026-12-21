package activity

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/hanoii/devopsy-cli/internal/report"
)

// socketDir is a directory of the test's own short enough for a socket's path, which macOS caps
// at 104 bytes and a t.TempDir() there nears.
func socketDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "dvs")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// listen binds a datagram socket at a path in a short directory of the test's own, its receive
// buffer room for a few copies, closed when the test ends.
func listen(t *testing.T) (string, *net.UnixConn) {
	t.Helper()
	path := filepath.Join(socketDir(t), "log")
	c, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: path, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	_ = c.SetReadBuffer(64 << 10)
	return path, c
}

// received are the datagrams c holds now, each read within a second of the first.
func received(t *testing.T, c *net.UnixConn, n int) [][]byte {
	t.Helper()
	var ds [][]byte
	buf := make([]byte, 2*MaxDatagram)
	for range n {
		_ = c.SetReadDeadline(time.Now().Add(time.Second))
		k, err := c.Read(buf)
		if err != nil {
			t.Fatalf("datagram %d of %d: %v", len(ds)+1, n, err)
		}
		ds = append(ds, bytes.Clone(buf[:k]))
	}
	return ds
}

// noCopy says c holds no datagram now.
func noCopy(t *testing.T, c *net.UnixConn) {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	buf := make([]byte, 2*MaxDatagram)
	if k, err := c.Read(buf); err == nil {
		t.Errorf("a datagram sent: %q", buf[:k])
	}
}

// jsonOf is a datagram's JSON, from its last ` {"t":"`, and its words before it, with the header.
func jsonOf(t *testing.T, d []byte) (head, words string, line []byte) {
	t.Helper()
	i := bytes.LastIndex(d, []byte(` {"t":"`))
	if i < 0 {
		t.Fatalf("no JSON in %q", d)
	}
	h, w, ok := strings.Cut(string(d[:i]), ": ")
	if !ok {
		t.Fatalf("no header in %q", d)
	}
	return h + ": ", w, d[i+1:]
}

// A line's copy is its words, then the line as the log has it without its msg, byte for byte,
// its keys in their order, with the severity of its result and its pid; one the log did not take
// says so before its words, at warning at least.
func TestDatagram(t *testing.T) {
	t.Parallel()
	b, err := Encode(Line{T: "2026-12-01T14:02:11.412Z", Op: "1764597611.3fa2c1", Kind: KindRelease, Phase: PhaseEnd, Result: ResultFailed, Env: "shop/prod", Step: "run", User: "devopsy"}, time.Now(), MaxLine)
	if err != nil {
		t.Fatal(err)
	}
	var l Line
	if err := json.Unmarshal(b, &l); err != nil {
		t.Fatal(err)
	}
	want := `<11>devopsy[42]: ` + l.Msg + ` {"t":"2026-12-01T14:02:11.412Z","op":"1764597611.3fa2c1","kind":"release","phase":"end","result":"failed","step":"run","env":"shop/prod","user":"devopsy"}`
	if got := string(Datagram(b, true, 42)); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	ok, err := Encode(Line{Kind: KindServerSetup, Phase: PhaseEnd, Result: ResultOK, User: "devopsy"}, time.Now(), MaxLine)
	if err != nil {
		t.Fatal(err)
	}
	if head, words, _ := jsonOf(t, Datagram(ok, false, 42)); head != "<12>devopsy[42]: " || !strings.HasPrefix(words, unwrittenPrefix) {
		t.Errorf("a line not taken: %q %q", head, words)
	}
	if head, _, _ := jsonOf(t, Datagram(b, false, 42)); head != "<11>devopsy[42]: " {
		t.Errorf("a failed line not taken, its severity lowered: %q", head)
	}
	if Datagram([]byte("{\"t\":\"x\"}\n"), true, 1) != nil || Datagram([]byte("not json\n"), true, 1) != nil {
		t.Error("bytes that are no line copied")
	}
}

// Every result an end carries has its severity, an error where something is wrong and nothing
// put it back, a warning where something went back; a code said for the admin and a not-written
// line are a warning at least, a line with no result info.
func TestEveryResultHasASeverity(t *testing.T) {
	t.Parallel()
	for _, r := range Results {
		if _, ok := resultSeverity[r]; !ok {
			t.Errorf("result %s has no severity", r)
		}
	}
	for _, c := range []struct {
		l    Line
		want int
	}{
		{Line{Kind: KindRelease, Result: ResultFailed}, SeverityErr},
		{Line{Kind: KindRelease, Result: ResultLiveServicesDown}, SeverityErr},
		{Line{Kind: KindRelease, Result: ResultRolledBack}, SeverityWarning},
		{Line{Kind: KindRelease, Result: ResultCut}, SeverityWarning},
		{Line{Kind: KindRelease, Result: ResultBusy}, SeverityInfo},
		{Line{Kind: KindRelease, Result: ResultRefused}, SeverityInfo},
		{Line{Kind: KindRelease, Phase: PhaseStart}, SeverityInfo},
		{Line{Kind: KindAdminCode, Code: "W0001"}, SeverityWarning},
		{Line{Kind: KindDoorRefused, Code: "W0011"}, SeverityWarning},
		{Line{Kind: KindDoorRefused}, SeverityInfo},
		{Line{Kind: KindNotWritten, Capped: KindCompose}, SeverityWarning},
		{Line{Kind: KindSyncKeyAdded, Result: ResultOK}, SeverityInfo},
		{Line{Kind: KindCompose, Phase: PhaseExec}, SeverityInfo},
	} {
		if got := Severity(c.l); got != c.want {
			t.Errorf("%s %s code %q: %d, want %d", c.l.Kind, c.l.Result, c.l.Code, got, c.want)
		}
	}
}

// hostile is words a caller could put in any field: a newline, an escape, a DEL, C1 controls, a
// bidi control, bytes that are no UTF-8, and the sequence a reader finds the copy's JSON by.
const hostile = "a\nb\x1b[31mc\x7fd\u0085e\u009bf‮g\xff\xfeh {\"t\":\"i"

// Every field's words reach the log and the copy escaped: the line holds no DEL, C1 or bidi
// control, and its copy is one datagram of valid UTF-8 with no control character but a tab and
// no bidi control in its words, its JSON found at its last ` {"t":"` and read back the line's.
func TestDatagramsEscapeEveryField(t *testing.T) {
	t.Parallel()
	l := Line{Kind: KindRelease, Phase: PhaseEnd, Result: ResultFailed}
	v := reflect.ValueOf(&l).Elem()
	for i := range v.NumField() {
		f := v.Field(i)
		switch {
		case v.Type().Field(i).Name == "Kind" || v.Type().Field(i).Name == "Phase" || v.Type().Field(i).Name == "Result":
		case f.Kind() == reflect.String:
			f.SetString(hostile)
		case f.Kind() == reflect.Slice:
			f.Set(reflect.ValueOf([]string{hostile}))
		}
	}
	// msg is its kind's words, which hold a field's (the step's, the environment's).
	b, err := Encode(l, time.Now(), MaxLine)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.ContainsFunc(b[:len(b)-1], func(r rune) bool { return r == '\n' || report.Escaped(r) }) || !utf8.Valid(b) {
		t.Errorf("the line holds a character a terminal acts on: %q", b)
	}
	var written Line
	if err := json.Unmarshal(b, &written); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(written.Msg, "‮") {
		t.Fatalf("the words hold no field's: %q", written.Msg)
	}
	d := Datagram(b, true, 7)
	_, words, rest := jsonOf(t, d)
	if !utf8.Valid(d) || strings.ContainsFunc(words, report.Escaped) {
		t.Errorf("the copy's words hold a character a terminal acts on: %q", words)
	}
	var back Line
	if err := json.Unmarshal(rest, &back); err != nil {
		t.Fatalf("the copy's JSON: %v\n%s", err, rest)
	}
	back.Msg = written.Msg
	if !reflect.DeepEqual(back, written) {
		t.Errorf("the copy's JSON read back\n%+v\nwant the line's\n%+v", back, written)
	}
}

// A line holds no object or map within it: the copy's JSON is found at the last ` {"t":"`,
// which a line's own nested object would hold.
func TestALineHoldsNoObject(t *testing.T) {
	t.Parallel()
	ty := reflect.TypeFor[Line]()
	for i := range ty.NumField() {
		k := ty.Field(i).Type
		for k.Kind() == reflect.Pointer || k.Kind() == reflect.Slice {
			k = k.Elem()
		}
		if k.Kind() == reflect.Struct || k.Kind() == reflect.Map || k.Kind() == reflect.Interface {
			t.Errorf("Line.%s is a %s", ty.Field(i).Name, ty.Field(i).Type)
		}
	}
}

// Words past the datagram's cap are cut whole, the JSON never; and no line the log takes, with
// the longest header and words cut, is past it.
func TestDatagramsFitTheirCap(t *testing.T) {
	t.Parallel()
	long, err := json.Marshal(Line{T: "2026-12-01T14:02:11.412Z", Kind: KindRelease, Phase: PhaseEnd, Result: ResultOK, Msg: strings.Repeat("\x01", 3000), Env: "shop/prod"})
	if err != nil {
		t.Fatal(err)
	}
	d := Datagram(append(long, '\n'), false, 1)
	_, words, rest := jsonOf(t, d)
	if len(d) > MaxDatagram || words != unwrittenPrefix+cutWords || !json.Valid(rest) {
		t.Errorf("a copy of %d bytes, words %q, its JSON whole %v", len(d), words, json.Valid(rest))
	}
	if most := len(fmt.Sprintf("<%d>devopsy[%d]: ", 11, 1<<31)) + len(unwrittenPrefix) + len(cutWords) + 1 + MaxLine; most > MaxDatagram {
		t.Errorf("a line's copy may be %d bytes, past %d", most, MaxDatagram)
	}
}

// Append copies each line it encoded to the socket, the line the log took and the one it did not
// (no log at its path), the second said unwritten.
func TestAppendCopiesEachLine(t *testing.T) {
	t.Parallel()
	sock, c := listen(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "activity.log")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	g := Log{Path: path, Unwritten: filepath.Join(dir, "unwritten"), Syslog: sock}
	g.Append(Line{Kind: KindServerSetup, Phase: PhaseEnd, Result: ResultOK})
	written, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	ds := received(t, c, 1)
	if want := Datagram(written, true, os.Getpid()); !bytes.Equal(ds[0], want) {
		t.Errorf("copy\n%s\nwant\n%s", ds[0], want)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	g.Append(Line{Kind: KindServerSetup, Phase: PhaseEnd, Result: ResultOK})
	if _, words, _ := jsonOf(t, received(t, c, 1)[0]); !strings.HasPrefix(words, unwrittenPrefix) || UnwrittenCount(g.Unwritten) != 1 {
		t.Errorf("a line the log did not take: copied %q, counted %d", words, UnwrittenCount(g.Unwritten))
	}
	g.Syslog = ""
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	g.Append(Line{Kind: KindServerSetup, Phase: PhaseEnd, Result: ResultOK})
	noCopy(t, c)
}

// Whatever is at the socket's path, or nothing, a line is written as without it, at once, and a
// look says what the copy meets: a datagram socket takes it, nothing there or a path too long for
// an address is none, a stream socket takes no datagram, and a socket nothing listens on, or one
// nothing reads that is full, drops it.
func TestAppendWhateverIsAtTheSocket(t *testing.T) {
	t.Parallel()
	dir := socketDir(t)
	stream := filepath.Join(dir, "stream")
	ln, err := net.Listen("unix", stream)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	left := filepath.Join(dir, "left")
	lc, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: left, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	lc.Close()
	// A socket nothing reads, its queue filled.
	full, _ := listen(t)
	for range 2000 {
		sendDatagram(full, bytes.Repeat([]byte{'x'}, 1000))
	}
	for _, c := range []struct {
		path, state string
	}{
		{filepath.Join(dir, "none"), SyslogNone},
		{"/" + strings.Repeat("x", 200), SyslogNone},
		{stream, SyslogNoDatagram},
		{left, SyslogUnheard},
		{full, SyslogCopied},
	} {
		if got := SyslogState(c.path); got != c.state {
			t.Errorf("%s: %s, want %s", c.path, got, c.state)
		}
		logDir := t.TempDir()
		path := filepath.Join(logDir, "activity.log")
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		g := Log{Path: path, Unwritten: filepath.Join(logDir, "unwritten"), Syslog: c.path}
		start := time.Now()
		g.Append(Line{Kind: KindServerSetup, Phase: PhaseEnd, Result: ResultOK})
		if took := time.Since(start); took > time.Second {
			t.Errorf("%s: a line took %v", c.path, took)
		}
		if b, err := os.ReadFile(path); err != nil || bytes.Count(b, []byte{'\n'}) != 1 || UnwrittenCount(g.Unwritten) != 0 {
			t.Errorf("%s: the log holds %q (%v), counted %d", c.path, b, err, UnwrittenCount(g.Unwritten))
		}
	}
}

// A door's turn copies each line it wrote, a not-written line past the hour's lines among them,
// and none it held, nor one the file did not take.
func TestATurnCopiesWhatItWrote(t *testing.T) {
	t.Parallel()
	sock, c := listen(t)
	at := time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC)
	p := projectAt(t, 2, &at)
	p.Syslog = sock
	for _, verb := range []string{"up", "exec", "run", "start"} {
		turn(t, p, composeLine(verb))
	}
	written, err := os.ReadFile(p.Path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.SplitAfter(strings.TrimSuffix(string(written), "\n"), "\n")
	ds := received(t, c, len(lines))
	for i, l := range lines {
		if want := Datagram([]byte(l), true, os.Getpid()); !bytes.Equal(ds[i], want) {
			t.Errorf("copy %d\n%s\nwant\n%s", i, ds[i], want)
		}
	}
	if !strings.Contains(string(ds[len(ds)-1]), `"kind":"not-written"`) || !strings.HasPrefix(string(ds[len(ds)-1]), "<12>") {
		t.Errorf("the not-written line's copy: %s", ds[len(ds)-1])
	}
	if fate := turn(t, p, composeLine("run")); fate != CappedHeld {
		t.Fatalf("a capped line's key again: %v", fate)
	}
	noCopy(t, c)
	// A file that does not take the line: opened to read alone.
	f, err := os.Open(p.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	at = at.Add(time.Hour)
	if _, err := p.Turn(f, composeLine("up")); err == nil {
		t.Fatal("a file opened to read took a line")
	}
	noCopy(t, c)
}
