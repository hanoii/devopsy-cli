package main

import (
	"bytes"
	"context"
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

// joinLogs is --log's view of what LogReadScript printed: the session's
// log (remote.LogFile) with each part of the server's (remote.
// ServerLogFile) after the anchor with its tag (remote.LogAnchor, the
// tag shown nowhere), cleaned like the session's and indented. Parts no
// anchor claims (an operator gone before saving its log) follow at the
// end, under their own time. The two never overlap: the session's log
// stops at the switch (remote.SwitchMarker).
// framedLog is a line of the server's log the server's devopsy framed with its session's token
// (report.Frames), its text the second group.
var framedLog = regexp.MustCompile(`^\x1e[0-9a-f]{32}[:+\-.>\[=\]](.*)\x1f[0-9a-f]{32}$`)

// unframed is a line of the server's log with no frame around it: --log shows no token, and
// proves nothing of the server's log yet (each line shows as any other).
func unframed(line string) string {
	if m := framedLog.FindStringSubmatch(line); m != nil {
		return m[1]
	}
	return line
}

func joinLogs(out []byte) []byte {
	session, server, _ := strings.Cut(string(out), remote.LogServerPart+"\n")
	type part struct {
		at, tag string
		lines   []logLine
		shown   bool
	}
	var parts []*part
	byTag := map[string]*part{}
	for _, line := range strings.Split(strings.TrimSuffix(server, "\n"), "\n") {
		if head, ok := strings.CutPrefix(line, remote.LogSection); ok {
			p := &part{at: head}
			if len(head) > len(logTime) {
				p.at, p.tag = head[:len(logTime)], strings.TrimSpace(head[len(logTime):])
				byTag[p.tag] = p
			}
			parts = append(parts, p)
		} else {
			// Lines before any section (a detached step's, written ahead
			// of the activation's) are a part of their own, at the first
			// section's time, never dropped (review: a release snapshot's
			// lines were in no --log).
			if len(parts) == 0 {
				parts = append(parts, &part{})
			}
			p := parts[len(parts)-1]
			p.lines = append(p.lines, logLine{text: unframed(line)})
		}
	}
	if len(parts) > 1 && parts[0].at == "" {
		parts[0].at = parts[1].at
	}
	indent := strings.Repeat(" ", len(logTime)+1)
	var b strings.Builder
	put := func(p *part) {
		p.shown = true
		for _, line := range cleanLines(p.lines) {
			b.WriteString(indent + line.text + "\n")
		}
	}
	for _, line := range strings.SplitAfter(session, "\n") {
		if line == "" {
			continue
		}
		// Every line shown after its time and a space, devopsy's as any other's (logKind).
		if len(line) > len(logTime) && (line[len(logTime)] == '=' || line[len(logTime)] == '>') {
			line = line[:len(logTime)] + " " + line[len(logTime)+1:]
		}
		if len(line) > len(logTime) {
			if tag, ok := strings.CutPrefix(strings.TrimRight(line[len(logTime)+1:], "\n"), remote.LogAnchor); ok {
				b.WriteString(line[:len(logTime)+1] + remote.LogAnchor + "\n")
				if p := byTag[strings.TrimSpace(tag)]; p != nil && !p.shown {
					put(p)
				}
				continue
			}
		}
		b.WriteString(line)
	}
	for _, p := range parts {
		// A part with nothing to show (no server log: a release cut before its switch, a
		// --log the server refused) gets no heading either.
		if !p.shown && len(cleanLines(p.lines)) > 0 {
			b.WriteString(p.at + " " + remote.LogAnchor + "\n")
			put(p)
		}
	}
	return []byte(b.String())
}
