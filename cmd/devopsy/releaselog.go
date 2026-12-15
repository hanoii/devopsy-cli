package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// maxReleaseLog caps the lines a release log keeps, a progress
// display's redrawn lines not counted: a runaway build log stays on the
// screen, not on the server. Past it only devopsy's own lines are kept
// (logLine.own).
const maxReleaseLog = 8 << 20

// releaseLog records a release or rollback as it runs: devopsy's own
// messages, the local steps' command lines and results, and the server
// session's output, each line with the time it started. It is saved on the
// server at the end (save, beside the release it is of), for devopsy @<target> --log. Local steps' own
// output stays on the screen: piping it would take their terminal away
// (docker's progress, colors).
type releaseLog struct {
	mu    sync.Mutex
	lines []logLine
	// cur is the line being written, started at start, another program's.
	cur   bytes.Buffer
	start time.Time
	// size is what lines holds, in bytes; full is past maxReleaseLog.
	size int
	full bool
}

// A logLine is a log's line, its time and its text, own when it is devopsy's: the operator's
// own, or one the session proved (report.ProofReader), relayed too when the session's devopsy
// passed it on from another server's (report.Sink.Relayed), its text that server's relay mark
// first. In the log's text an own line's time is followed by '=', a relayed one's by '>', any
// other's by a space (logKind), so no server line can claim one.
type logLine struct {
	at      time.Time
	text    string
	own     bool
	relayed bool
}

// logKind is what follows a log line's time: '=' for a line of devopsy's, '>' for one it relayed,
// else a space.
func logKind(line logLine) string {
	switch {
	case line.relayed:
		return ">"
	case line.own:
		return "="
	}
	return " "
}

// logTime is a log line's time, in UTC (the header says so).
const logTime = "2006-01-02 15:04:05"

func newReleaseLog(what string, t *remote.Target) *releaseLog {
	l := &releaseLog{}
	l.Line(fmt.Sprintf("devopsy %s: %s of %s (%s:%s) by %s, times in UTC", version, what, t.Address, t.Host, t.Path,
		remote.Whoami()))
	return l
}

func (l *releaseLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := len(p)
	now := time.Now()
	for len(p) > 0 {
		if l.cur.Len() == 0 {
			l.start = now
		}
		i := bytes.IndexByte(p, '\n')
		line := p
		if i >= 0 {
			line = p[:i]
		}
		// A line with no end holds no more than the cap.
		if room := maxReleaseLog - l.cur.Len(); len(line) > room {
			line = line[:max(room, 0)]
		}
		l.cur.Write(line)
		if i < 0 {
			break
		}
		l.flush(now, false, false)
		p = p[i+1:]
	}
	return n, nil
}

// flush ends the current line, own when it is devopsy's: it drops the lines a progress
// display's redraw supersedes, then keeps the line while the log is under the cap, and past it
// only a line of devopsy's own.
func (l *releaseLog) flush(now time.Time, own, relayed bool) {
	text := l.cur.String()
	l.cur.Reset()
	if !l.full {
		var dropped []logLine
		if !own {
			l.lines, dropped, text = redraw(l.lines, text)
		}
		for _, d := range dropped {
			l.size -= len(d.text)
		}
		if l.size+len(text) <= maxReleaseLog {
			l.size += len(text)
			l.lines = append(l.lines, logLine{l.start, text, own, relayed})
			return
		}
		l.full = true
		l.lines = append(l.lines, logLine{now, "[devopsy: log truncated]", true, false})
	}
	if own {
		l.lines = append(l.lines, logLine{l.start, text, own, relayed})
	}
}

// Line records one line of devopsy's own.
func (l *releaseLog) Line(s string) {
	l.Proven(s)
}

// Proven records a line the session proved, as devopsy's own, after the line another program
// left unended, which it ends first: a step's unended words would otherwise start it. Each line
// of what the operator says goes as one.
func (l *releaseLog) Proven(line string) { l.proven(line, false) }

// Relayed records a line a child's devopsy proved, passed on by the session's, as a relayed line
// of devopsy's: kept as its own are, never read for the words that pick a release (ownMatch).
func (l *releaseLog) Relayed(line string) { l.proven(line, true) }

func (l *releaseLog) proven(line string, relayed bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if l.cur.Len() > 0 {
		l.flush(now, false, false)
	}
	for part := range strings.SplitSeq(line, "\n") {
		l.start = now
		l.cur.WriteString(part[:min(len(part), maxReleaseLog)])
		l.flush(now, true, relayed)
	}
}

// save ends the log with what's exit, code, and saves it on t's server beside release id
// (LogSaveScript), after that release's own log when after: a session that ran in a release (a
// reload, a snapshot, a sync, a restore, a rollback) appends its log to it, its id what in
// finds in the session's words (its first group), nothing saved when they name none. A save
// that fails warns, what naming the log.
func (l *releaseLog) save(t *remote.Target, what string, code int, id string, in *regexp.Regexp, after bool) {
	l.Line(report.Line(report.InfoLevel, fmt.Sprintf("%s exited %d", what, code)))
	text := l.Text()
	if in != nil {
		if id = l.ownMatch(in); id == "" {
			return
		}
	}
	if after {
		text = append([]byte("\n"), text...)
	}
	c, err := remote.Call{Target: t, Script: remote.LogSaveScript(t, id, after), Stdin: bytes.NewReader(text), Stdout: io.Discard}.Run(context.Background())
	if err != nil || c != 0 {
		why := fmt.Sprint(c)
		if err != nil {
			why = err.Error()
		}
		report.Warn(fmt.Sprintf("could not save the %s log on the server (%s)", what, why))
	}
}

// rollingBackTo is the line a rollback's script prints once it has picked
// the release to restore, or the one finishing a cut rollback.
var rollingBackTo = regexp.MustCompile(regexp.QuoteMeta(report.Prefix) + `(?:rolling back|finishing the rollback) to ([0-9]{14})`)

// terminalCodes are colors and cursor movements, which make no sense in a
// file.
var terminalCodes = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(\x07|\x1b\\)|\x1b[()][0-9A-Za-z]`)

// spinner is a line of a progress display still running (compose's
// "⠋ Container ... Starting"): only its final state (✔, ✘) is kept.
var spinner = regexp.MustCompile(`^\s*[\x{2800}-\x{28FF}]`)

// cursorUp is a progress display (BuildKit's, on a terminal) going back
// up n lines to redraw them: those n lines are superseded.
var cursorUp = regexp.MustCompile(`\x1b\[([0-9]*)A`)

// redraw applies another program's line's moves up (cursorUp) to the lines
// before it: it returns them without the ones it supersedes, those it
// dropped, and the line without the moves. A move reaches back only over
// other programs' lines after devopsy's last one, and an own line's text
// never goes through it: a step's cursor-up would otherwise drop devopsy's
// lines from the log, the one naming the release it is saved beside
// included.
func redraw(before []logLine, text string) (kept, dropped []logLine, rest string) {
	others := 0
	for others < len(before) && !before[len(before)-1-others].own {
		others++
	}
	for _, m := range cursorUp.FindAllStringSubmatch(text, -1) {
		n := 1
		if m[1] != "" {
			n, _ = strconv.Atoi(m[1])
		}
		n = min(n, others)
		others -= n
		dropped = append(dropped, before[len(before)-n:]...)
		before = before[:len(before)-n]
	}
	return before, dropped, cursorUp.ReplaceAllString(text, "")
}

// Text is the log as plain text, each line after its time: without
// terminal codes, with only the last state of lines a progress display
// rewrote, and without the empty lines its redraws leave.
func (l *releaseLog) Text() []byte {
	l.mu.Lock()
	lines := l.lines
	if l.cur.Len() > 0 {
		lines = append(lines[:len(lines):len(lines)], logLine{l.start, l.cur.String(), false, false})
	}
	l.mu.Unlock()
	var b strings.Builder
	for _, line := range cleanLines(lines) {
		b.WriteString(line.at.UTC().Format(logTime) + logKind(line) + line.text + "\n")
	}
	return []byte(b.String())
}

// ownMatch is in's first group in the first of devopsy's own lines it matches from the line's
// start, "" for none: the words that pick the release a log is saved to are devopsy's, never a
// step's, nor a step's quoted in a line of devopsy's, nor a line another server's devopsy said.
func (l *releaseLog) ownMatch(in *regexp.Regexp) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, line := range l.lines {
		if m := in.FindStringSubmatchIndex(line.text); line.own && !line.relayed && m != nil && m[0] == 0 {
			return line.text[m[2]:m[3]]
		}
	}
	return ""
}

// cleanLines are lines as a file shows them: without terminal codes, with
// only the last state of lines a progress display rewrote, and without
// the empty lines its redraws leave, nor a spinner's.
func cleanLines(lines []logLine) []logLine {
	// Frames: a line that moves the cursor up n lines redraws them, so
	// those n go, empty ones included (hence they are dropped only below).
	var out []logLine
	for _, line := range lines {
		text := line.text
		if !line.own {
			out, _, text = redraw(out, text)
		}
		text = strings.TrimRight(terminalCodes.ReplaceAllString(text, ""), "\r")
		if j := strings.LastIndex(text, "\r"); j >= 0 {
			text = text[j+1:]
		}
		out = append(out, logLine{line.at, strings.TrimRight(text, " \t"), line.own, line.relayed})
	}
	kept := out[:0]
	for _, line := range out {
		if strings.TrimSpace(line.text) != "" && !spinner.MatchString(line.text) {
			kept = append(kept, line)
		}
	}
	return kept
}

// A logRow is a row --log shows: its time (a session log line's, a part's heading's; spaces for a
// server part's line, indented under it; "" for a line of no such shape), its text, and its kind
// as the session's log writes it (logKind: '=' devopsy's, '>' relayed from a child's, ' ' any
// other's).
type logRow struct {
	at   string
	text string
	kind byte
}

// plain is r as a pipe gets it: its time, a space and its text, the kind shown nowhere.
func (r logRow) plain() string {
	if r.at == "" {
		return r.text
	}
	return r.at + " " + r.text
}

// logParts are LogReadScript's files by name (remote.LogFiles), each read by the size before it: a
// part missing or cut short is empty, and so is every part after it. With no first size (nothing
// printed, or no number first) it is an error: no log read, never an empty one.
func logParts(out []byte) (map[string][]byte, error) {
	parts := map[string][]byte{}
	for i, name := range remote.LogFiles {
		nl := bytes.IndexByte(out, '\n')
		n, err := -1, error(nil)
		if nl >= 0 {
			n, err = strconv.Atoi(string(out[:nl]))
		}
		if nl < 0 || err != nil || n < 0 {
			if i == 0 {
				return nil, errors.New("the logs the server sent do not read: no size before the first")
			}
			break
		}
		if n > len(out)-nl-1 {
			break
		}
		parts[name], out = out[nl+1:nl+1+n], out[nl+1+n:]
	}
	return parts, nil
}

// joinLogs is --log's view of what LogReadScript printed (logParts): the session's log (remote.LogFile), its
// lines' kinds as the operator wrote them, with each part of the server's (remote.ServerLogFile)
// or the snapshot's log (remote.SnapshotLogFile, a manual take's tars) after the anchor naming
// that log with its tag (remote.LogAnchors, the tag shown nowhere), the part cleaned like the
// session's and indented. A line of the server's or the snapshot's log is devopsy's only when a
// token of the release's proofs (remote.ProofsFile) proves it (serverLogLines), never one a line
// of the log names. Parts no anchor claims (an operator gone before saving its log, a release
// snapshot's detached tar, which no session follows) follow at the end, under their own time and
// their log's anchor as a heading, the snapshot log's after the server's. A section line is one
// only when its time parses (logSection): any other is a line of the log, whatever it starts
// with, and no word of it reaches a heading. The two never overlap: the session's log stops at
// the switch (remote.SwitchMarker).
func joinLogs(files map[string][]byte) []logRow {
	tokens := strings.Fields(string(files[remote.ProofsFile]))
	session := files[remote.LogFile]
	var parts []*logPart
	byTag := map[string]map[string]*logPart{}
	for _, file := range []string{remote.ServerLogFile, remote.SnapshotLogFile} {
		byTag[file] = map[string]*logPart{}
		for _, p := range logPartsOf(files[file], tokens, remote.LogAnchors[file]) {
			parts = append(parts, p)
			if p.tag != "" {
				byTag[file][p.tag] = p
			}
		}
	}
	indent := strings.Repeat(" ", len(logTime))
	var rows []logRow
	put := func(p *logPart) {
		p.shown = true
		for _, line := range cleanLines(p.lines) {
			rows = append(rows, logRow{indent, line.text, logKind(line)[0]})
		}
	}
	for _, line := range strings.Split(strings.TrimSuffix(string(session), "\n"), "\n") {
		if line == "" {
			continue
		}
		if len(line) <= len(logTime) {
			rows = append(rows, logRow{"", line, ' '})
			continue
		}
		row := logRow{line[:len(logTime)], line[len(logTime)+1:], line[len(logTime)]}
		if row.kind != '=' && row.kind != '>' {
			row.kind = ' '
		}
		if file, tag, ok := anchorOf(row); ok {
			row.text = remote.LogAnchors[file]
			rows = append(rows, row)
			if p := byTag[file][tag]; p != nil && !p.shown {
				put(p)
			}
			continue
		}
		rows = append(rows, row)
	}
	for _, p := range parts {
		// A part with nothing to show (no server log: a release cut before its switch, a
		// --log the server refused) gets no heading either.
		if !p.shown && len(cleanLines(p.lines)) > 0 {
			rows = append(rows, logRow{p.at, p.heading, '='})
			put(p)
		}
	}
	return rows
}

// anchorOf reads row as an anchor (cutLog.at): the log it names, by its file (remote.LogAnchors),
// and its tag. An anchor is a line of devopsy's alone: a step printing its words claims nothing.
func anchorOf(row logRow) (file, tag string, ok bool) {
	if row.kind != '=' {
		return "", "", false
	}
	for file, anchor := range remote.LogAnchors {
		if tag, ok := strings.CutPrefix(row.text, anchor); ok {
			return file, strings.TrimSpace(tag), true
		}
	}
	return "", "", false
}

// A logPart is a part of a server log (the server's or the snapshot's): its section's time and
// tag, the heading it shows under when no anchor claims it, its lines, and whether --log put it
// yet.
type logPart struct {
	at, tag, heading string
	lines            []logLine
	shown            bool
}

// logPartsOf are a server log's parts, read by the release's tokens (serverLogLines), each
// starting at a section line (logSection), under heading when no anchor claims it. Lines before
// any section, which no part of devopsy's writes, are a part of their own, at the first section's
// time, never dropped: whatever a log holds shows.
func logPartsOf(log []byte, tokens []string, heading string) []*logPart {
	var parts []*logPart
	for _, line := range serverLogLines(log, tokens) {
		if at, tag, ok := logSection(line); ok {
			parts = append(parts, &logPart{at: at, tag: tag, heading: heading})
			continue
		}
		if len(parts) == 0 {
			parts = append(parts, &logPart{heading: heading})
		}
		p := parts[len(parts)-1]
		p.lines = append(p.lines, line)
	}
	if len(parts) > 1 && parts[0].at == "" {
		parts[0].at = parts[1].at
	}
	return parts
}

// logSection reads line as a section line of the server's log (remote.LogSection): its time, the
// logTime layout, and its tag after it, "" with none; false for a line of devopsy's own or one
// whose time does not parse, which is a line of the log.
func logSection(line logLine) (at, tag string, ok bool) {
	head, ok := strings.CutPrefix(line.text, remote.LogSection)
	if !ok || line.own || len(head) < len(logTime) {
		return "", "", false
	}
	if _, err := time.Parse(logTime, head[:len(logTime)]); err != nil {
		return "", "", false
	}
	rest := head[len(logTime):]
	if rest != "" && rest[0] != ' ' {
		return "", "", false
	}
	return head[:len(logTime)], strings.TrimSpace(rest), true
}

// printLog shows --log's rows as a session's lines show (printServers): at a terminal a row of
// devopsy's under the server's second mark (Stream.Proven), its time after the mark and its own
// Prefix dropped, one relayed from a child's under the child's too ("devopsy@vm2:dev: "), and
// every other under the first, padded to the second's width so the times line up
// (Stream.AlignOwn); through a pipe each row as its time and text, as the log has them.
func printLog(t *remote.Target, rows []logRow) {
	shown := remote.Show(t)
	st, ok := shown.Out.(*report.Stream)
	if !ok {
		var b strings.Builder
		for _, r := range rows {
			b.WriteString(r.plain() + "\n")
		}
		printServers(t, b.String())
		return
	}
	st.AlignOwn()
	for _, r := range rows {
		lead := ""
		if r.at != "" {
			lead = r.at + " "
		}
		switch r.kind {
		case '=':
			st.Proven(report.Prefix + lead + strings.TrimPrefix(r.text, report.Prefix))
		case '>':
			// The relay's mark, then the child's devopsy's line: "devopsy@vm2:dev: <words>".
			text := r.text
			if mark, rest, ok := strings.Cut(text, " "); ok && strings.HasPrefix(mark, "@") {
				text = "devopsy" + mark + " " + strings.TrimPrefix(rest, report.Prefix)
			}
			st.Proven(report.Prefix + lead + text)
		default:
			_, _ = st.Write([]byte(r.plain() + "\n"))
		}
	}
	shown.Flush()
}

// serverLogLines are the lines of a server's log, a line devopsy framed with one of tokens own (or
// relayed), read by the one reader (report.ProofReader), which shows a whole frame of another
// token (a part whose token was never kept, a forgery) as its text, unproven, wherever it starts:
// no token shows.
func serverLogLines(log []byte, tokens []string) []logLine {
	lines := &logLines{}
	r := report.NewProofReader(lines).Tokens(tokens...)
	_, _ = r.Write(log)
	r.Flush()
	lines.end()
	return lines.lines
}

// logLines is a report.Sink keeping what a reader read as lines: plain bytes split at their
// newlines, a proven line as its own, a relayed one as relayed, after the plain row it came in,
// which it ends.
type logLines struct {
	lines []logLine
	row   []byte
}

func (l *logLines) Write(p []byte) (int, error) {
	l.row = append(l.row, p...)
	for {
		i := bytes.IndexByte(l.row, '\n')
		if i < 0 {
			return len(p), nil
		}
		l.lines = append(l.lines, logLine{text: string(l.row[:i])})
		l.row = l.row[i+1:]
	}
}

func (l *logLines) Proven(line string) {
	l.end()
	l.lines = append(l.lines, logLine{text: line, own: true})
}

func (l *logLines) Relayed(line string) {
	l.end()
	l.lines = append(l.lines, logLine{text: line, own: true, relayed: true})
}

// end ends the plain row left unended, if any.
func (l *logLines) end() {
	if len(l.row) > 0 {
		l.lines = append(l.lines, logLine{text: string(l.row)})
		l.row = nil
	}
}
