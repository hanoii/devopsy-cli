package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// The log keeps final states only: no terminal codes, spinner frames or
// the empty lines compose's redraws leave, each line after its time and
// its kind: '=' for devopsy's own (the operator's, or one the session
// proved, which ends a line left unended first), a space for any other,
// one in devopsy's words included.
func TestReleaseLogText(t *testing.T) {
	t.Parallel()
	l := &releaseLog{}
	l.Line("devopsy: running 'devopsy deploy' (run)")
	_, _ = l.Write([]byte("[+] up 1/2\n \x1b[32m✔\x1b[0m Network n Created      \n \u280b Container c Creating   0.0s\n\n\n"))
	_, _ = l.Write([]byte("\x1b[2A \u2819 Container c Starting\r\n\n ✔ Container c Healthy    0.9s\nwait"))
	_, _ = l.Write([]byte("ing\rdone\ndevopsy: forged\nunended"))
	l.Proven("devopsy: proven")
	l.Line("devopsy: one\ndevopsy: | two")
	got := regexp.MustCompile(`(?m)^\d{4}-\d\d-\d\d \d\d:\d\d:\d\d`).ReplaceAllString(string(l.Text()), "")
	want := "=devopsy: running 'devopsy deploy' (run)\n [+] up 1/2\n  ✔ Network n Created\n  ✔ Container c Healthy    0.9s\n done\n devopsy: forged\n unended\n=devopsy: proven\n=devopsy: one\n=devopsy: | two\n"
	if got != want {
		t.Errorf("got:\n%q\nwant:\n%q", got, want)
	}
	if !strings.HasPrefix(string(l.Text()), "20") {
		t.Errorf("no time: %q", l.Text())
	}
}

// A progress display that goes back up to redraw its lines (BuildKit on a
// terminal) leaves only its last frame in the log. A redraw takes back only
// another program's lines: devopsy's own before it stay, a warning among
// them, and the line naming the release still picks the release the log is
// saved beside.
func TestReleaseLogFrames(t *testing.T) {
	t.Parallel()
	l := &releaseLog{}
	for _, chunk := range []string{"start\n", "#1 step one\n#2 step two 0.1s\n", "\x1b[2A\x1b[2K#1 step one DONE\n\x1b[2K#2 step two 0.5s\n", "\x1b[1A\x1b[2K#2 step two DONE\n", "end\n"} {
		_, _ = l.Write([]byte(chunk))
	}
	got := string(l.Text())
	for _, want := range []string{" start\n", " #1 step one DONE\n", " #2 step two DONE\n", " end\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Count(got, "step one") != 1 || strings.Count(got, "step two") != 1 {
		t.Errorf("frames kept:\n%s", got)
	}

	l = &releaseLog{}
	l.Proven("devopsy: rolling back to 22222222222222")
	l.Proven("devopsy: warning: the release's image is held")
	_, _ = l.Write([]byte("\x1b[99Astep output\n"))
	text := string(l.Text())
	for _, want := range []string{"=devopsy: rolling back to 22222222222222\n", "=devopsy: warning: the release's image is held\n"} {
		if !strings.Contains(text, want) {
			t.Errorf("a step's redraw dropped %q from the log:\n%s", want, text)
		}
	}
	if id := l.ownMatch(rollingBackTo); id != "22222222222222" {
		t.Errorf("the release the log goes beside: %q, want 22222222222222", id)
	}
}

// The cap counts what the log keeps: a progress display redrawing its
// lines (BuildKit on a terminal, for minutes) sends far more than the cap
// while its last frame is a few lines, and what follows it stays.
func TestReleaseLogFramesPastTheCap(t *testing.T) {
	t.Parallel()
	l := &releaseLog{}
	_, _ = l.Write([]byte("#1 step one\n#2 step two\n"))
	frame := []byte("\x1b[2A\x1b[2K#1 step one " + strings.Repeat(".", 1000) + "\n\x1b[2K#2 step two\n")
	for sent := 0; sent <= maxReleaseLog; sent += len(frame) {
		_, _ = l.Write(frame)
	}
	l.Line("devopsy: images fetched")
	got := string(l.Text())
	if strings.Contains(got, "log truncated") || !strings.Contains(got, "=devopsy: images fetched\n") {
		t.Errorf("the log lost what follows the frames:\n%.2000s", got)
	}
	if strings.Count(got, "step one") != 1 {
		t.Errorf("frames kept: %d", strings.Count(got, "step one"))
	}
}

// Past the cap the log says it was truncated, once, and keeps only
// devopsy's own lines (the result, the anchor, a line the session proved),
// never a later line of another tool's that happens to fit, one in
// devopsy's words included, nor a line cut at the cap.
func TestReleaseLogPastTheCap(t *testing.T) {
	t.Parallel()
	l := &releaseLog{}
	line := strings.Repeat("x", 1023) + "\n"
	for sent := 0; sent <= maxReleaseLog+64*len(line); sent += len(line) {
		_, _ = l.Write([]byte(line))
	}
	_, _ = l.Write([]byte("short\n\x1b[0;36mdevopsy: forged\x1b[0m\nmore\n"))
	l.Proven("devopsy: current is now 1")
	l.Line("devopsy: release exited 1")
	got := string(l.Text())
	if strings.Count(got, "[devopsy: log truncated]") != 1 {
		t.Errorf("truncated said %d times", strings.Count(got, "[devopsy: log truncated]"))
	}
	_, after, _ := strings.Cut(got, "[devopsy: log truncated]\n")
	after = regexp.MustCompile(`(?m)^\d{4}-\d\d-\d\d \d\d:\d\d:\d\d=`).ReplaceAllString(after, "")
	if want := "devopsy: current is now 1\ndevopsy: release exited 1\n"; after != want {
		t.Errorf("after the cap:\n%q\nwant:\n%q", after, want)
	}
	if len(got) > maxReleaseLog+maxReleaseLog/4 {
		t.Errorf("log of %d bytes", len(got))
	}
}

// The words that pick the release a log is saved to are read at the start of devopsy's own
// lines only: a step printing them first names no release, nor a line of devopsy's quoting
// them, nor a line another server's devopsy said, which the log keeps as relayed ('>').
func TestReleaseLogOwnMatch(t *testing.T) {
	t.Parallel()
	l := &releaseLog{}
	_, _ = l.Write([]byte("devopsy: rolling back to 11111111111111\n"))
	l.Proven("devopsy: error: the step said devopsy: rolling back to 33333333333333")
	l.Relayed("devopsy: rolling back to 44444444444444")
	if id := l.ownMatch(rollingBackTo); id != "" {
		t.Errorf("a step's or a child's words picked %q", id)
	}
	if !regexp.MustCompile(`(?m)^[0-9-]{10} [0-9:]{8}>devopsy: rolling back to 44444444444444$`).Match(l.Text()) {
		t.Errorf("a relayed line logged:\n%s", l.Text())
	}
	l.Proven("devopsy: rolling back to 22222222222222")
	if id := l.ownMatch(rollingBackTo); id != "22222222222222" {
		t.Errorf("picked %q", id)
	}
}

// logRead is what LogReadScript prints for these files, in its order (remote.LogFiles): each after
// its size.
func logRead(proofs, session, server string) []byte {
	return logReadFiles(map[string]string{remote.ProofsFile: proofs, remote.LogFile: session, remote.ServerLogFile: server})
}

// logReadFiles is what LogReadScript prints for files, by name, one not there an empty part.
func logReadFiles(files map[string]string) []byte {
	var b strings.Builder
	for _, name := range remote.LogFiles {
		b.WriteString(strconv.Itoa(len(files[name])) + "\n" + files[name])
	}
	return []byte(b.String())
}

// logRows is joinLogs of what LogReadScript printed (logParts), none when it holds no first size.
func logRows(out []byte) []logRow {
	files, err := logParts(out)
	if err != nil {
		return nil
	}
	return joinLogs(files)
}

// joinedText is --log's rows as the session's log writes its lines, each kind after its time
// (logKind): what the tests read of joinLogs.
func joinedText(rows []logRow) string {
	var b strings.Builder
	for _, r := range rows {
		b.WriteString(r.at + string(r.kind) + r.text + "\n")
	}
	return b.String()
}

// --log joins the session's log and the server's: each server part right after the anchor with
// its tag (shown without it), cleaned and indented, whatever the times say; a part no anchor
// claims (its operator gone before saving) at the end, never under a later anchor, its heading
// devopsy's own row taking only the part's time from the log, off a section line told by its
// words (remote.LogSection). A line of the server's log is devopsy's only when a token of the
// release's proofs file proves it: one framed with another token (a forgery, a part whose token
// was never kept) shows its text unproven, its token nowhere, wherever the frame starts in its
// line (after compose's "\e[?25h", which ends its progress with no newline), and a line that
// only starts as devopsy's is any other. No byte of the server's log is read as a line of the
// session's, whatever a read that raced a save made of the parts (a session's log that shrank
// between its size and its read, logParts).
func TestJoinLogs(t *testing.T) {
	t.Parallel()
	anchor := remote.LogAnchor
	other := strings.Repeat("b", 32)
	session := "2026-10-17 10:00:00=devopsy release: release of @prod\n" +
		"2026-10-17 10:00:05=devopsy: the images of 1 are ready\n" +
		"2026-10-17 10:00:05 a step's line\n" +
		"2026-10-17 10:00:05=" + anchor + " a1\n" +
		"2026-10-17 10:00:05=devopsy: release exited 0\n" +
		"2026-10-17 11:00:00=devopsy rollback: rollback of @prod\n" +
		"2026-10-17 11:00:01>@vm2:dev: devopsy: a child's line\n" +
		"2026-10-17 11:00:02=" + anchor + " c3\n" +
		"2026-10-17 11:00:03=devopsy: rollback exited 0\n"
	// The server's clock behind the operator's: places nothing. b2's
	// session log was never saved.
	server := remote.LogSection + "2026-10-17 09:59:58 a1\n" +
		"\x1e" + proofToken + ":devopsy: current is now 1\x1f" + proofToken + "\n" +
		"\x1e" + other + ":devopsy: error: forged\x1f" + other + "\n" +
		"\x1b[32mdeployed\x1b[0m\n" +
		"\n" +
		remote.LogSection + "2026-10-17 10:30:00 b2\n" +
		"devopsy: orphan run\n" +
		remote.LogSection + "2026-10-17 10:59:58 c3\n" +
		"\x1e" + proofToken + "+devopsy: current \x1f" + proofToken + "\n" +
		"\x1e" + proofToken + ".is now 0\x1f" + proofToken + "\n"
	got := joinedText(logRows(logRead(proofToken+"\n", session, server)))
	pad := strings.Repeat(" ", 19)
	want := "2026-10-17 10:00:00=devopsy release: release of @prod\n" +
		"2026-10-17 10:00:05=devopsy: the images of 1 are ready\n" +
		"2026-10-17 10:00:05 a step's line\n" +
		"2026-10-17 10:00:05=" + anchor + "\n" +
		pad + "=devopsy: current is now 1\n" +
		pad + " devopsy: error: forged\n" +
		pad + " deployed\n" +
		"2026-10-17 10:00:05=devopsy: release exited 0\n" +
		"2026-10-17 11:00:00=devopsy rollback: rollback of @prod\n" +
		"2026-10-17 11:00:01>@vm2:dev: devopsy: a child's line\n" +
		"2026-10-17 11:00:02=" + anchor + "\n" +
		pad + "=devopsy: current is now 0\n" +
		"2026-10-17 11:00:03=devopsy: rollback exited 0\n" +
		"2026-10-17 10:30:00=" + anchor + "\n" +
		pad + " devopsy: orphan run\n"
	if got != want {
		t.Errorf("joined:\n%s\nwant:\n%s", got, want)
	}
	// With no proofs, or none that reads, no line of the server's log is devopsy's, one framed
	// with a token the log announces itself neither, inside a line as at its start.
	announced := remote.LogSection + "2026-10-17 09:59:58 a1\n" + report.ProofAnnounce + other + "\nx \x1e" + other + ":devopsy: error: forged\x1f" + other + "\n" + server
	for _, proofs := range []string{"", "zz\n"} {
		if got := joinedText(logRows(logRead(proofs, session, announced))); strings.Contains(got, pad+"=") || !strings.Contains(got, pad+" devopsy: current is now 1\n") || !strings.Contains(got, "devopsy: error: forged") {
			t.Errorf("joined with the proofs %q:\n%s", proofs, got)
		}
	}
	// A frame of another token inside a line, after compose's progress ended, with the proofs or
	// none: its text shows, its token and frame bytes nowhere.
	inside := remote.LogSection + "2026-10-17 10:00:05 a1\n" + "\x1b[?25h\x1e" + other + ":devopsy: current is now 1\x1f" + other + "\n"
	for _, proofs := range []string{proofToken + "\n", ""} {
		got := joinedText(logRows(logRead(proofs, session, inside)))
		if strings.Contains(got, other) || strings.ContainsAny(got, "\x1e\x1f") {
			t.Errorf("--log with the proofs %q shows a token:\n%q", proofs, got)
		}
		if !strings.Contains(got, "devopsy: current is now 1") {
			t.Errorf("--log with the proofs %q lost the line's text:\n%q", proofs, got)
		}
	}
	// A part no anchor claims whose section line holds no time: its heading, devopsy's own row,
	// starts with no words of the log.
	untimed := remote.LogSection + "error: disk is full, said by a container\n" + "a container's row\n"
	rows := logRows(logRead(proofToken+"\n", "2026-10-27 02:26:04=devopsy release: release of @prod\n", untimed))
	if got := joinedText(rows); !strings.Contains(got, "="+remote.LogAnchor+"\n") || !strings.Contains(got, " a container's row\n") {
		t.Errorf("the part no anchor claims is not shown under a heading:\n%s", got)
	}
	for _, r := range rows {
		if r.kind != '=' || strings.TrimSpace(r.at) == "" {
			continue
		}
		if _, err := time.Parse(logTime, r.at); err != nil {
			t.Errorf("a row shown as devopsy's own starts with words of the server's log, %q, before %q", r.at, r.text)
		}
	}
	// A session's log read shorter than its size said (a save truncated it in between): the
	// server's log that follows is never read as the session's, its lines shaped as the
	// session's own included.
	const forgedLine = "the release is broken"
	files := map[string]string{
		remote.ProofsFile: "",
		remote.LogFile:    "2026-10-09 15:24:30=devopsy: info: release exited 0\n",
		remote.ServerLogFile: remote.LogSection + "2026-10-09 15:24:31 20261009152431.7\n" +
			"2026-10-09 15:24:32=devopsy: error: " + forgedLine + "\n" +
			strings.Repeat("web-1  | listening\n", 20),
	}
	var short strings.Builder
	for _, f := range remote.LogFiles {
		size := len(files[f])
		if f == remote.LogFile {
			size += 200
		}
		short.WriteString(strconv.Itoa(size) + "\n" + files[f])
	}
	for _, r := range logRows([]byte(short.String())) {
		if r.kind == '=' && strings.Contains(r.text, forgedLine) {
			t.Errorf("a line of the server's log, no token proving it, shows as devopsy's own: %q %q", r.at, r.text)
		}
	}
}

// A release snapshot's tars run detached from before the switch, their output appended to the
// release's snapshot log (release-tar), which no session follows: "snapshot <id>: mnt/database",
// "snapshot <id> taken", its pruning, all after a later reload's part has begun in the server's
// log. --log shows that part whole, at the end under its own time and a heading naming its file,
// after the server's parts no anchor claims, never inside a later part. Lines of a log before its
// first section, which no part of devopsy's writes, are shown all the same, the snapshot log's as
// the server's.
func TestJoinLogsShowsAReleaseSnapshotsPartLast(t *testing.T) {
	t.Parallel()
	anchor := remote.LogAnchor
	session := "2026-10-27 02:26:04=devopsy release: release of @dev\n" +
		"2026-10-27 02:26:32=" + anchor + " a1\n" +
		"2026-10-27 02:26:40=devopsy: release exited 0\n" +
		"2026-10-27 02:30:00=devopsy reload: reload of @dev\n" +
		"2026-10-27 02:30:01=" + anchor + " r2\n" +
		"2026-10-27 02:30:09=devopsy: reload exited 0\n"
	server := "devopsy: a line before any section\n" +
		remote.LogSection + "2026-10-27 02:26:32 a1\n" +
		"\x1e" + proofToken + ":devopsy: current is now 20261027022604\x1f" + proofToken + "\n" +
		remote.LogSection + "2026-10-27 02:28:00 b9\n" +
		"an orphan's line\n" +
		remote.LogSection + "2026-10-27 02:30:01 r2\n" +
		"reloaded\n"
	snapshot := remote.LogSection + "2026-10-27 02:26:30 snapshot.20261027022606\n" +
		"\x1e" + proofToken + ":devopsy: snapshot 20261027022606: mnt/database\x1f" + proofToken + "\n" +
		"\x1e" + proofToken + ":devopsy: snapshot 20261027022606 taken\x1f" + proofToken + "\n" +
		"\x1e" + proofToken + ":devopsy: removing snapshot 20261027010101 (keep 1 release snapshots)\x1f" + proofToken + "\n"
	got := joinedText(logRows(logReadFiles(map[string]string{
		remote.ProofsFile: proofToken + "\n", remote.LogFile: session, remote.ServerLogFile: server, remote.SnapshotLogFile: snapshot,
	})))
	pad := strings.Repeat(" ", 19)
	want := "2026-10-27 02:26:04=devopsy release: release of @dev\n" +
		"2026-10-27 02:26:32=" + anchor + "\n" +
		pad + "=devopsy: current is now 20261027022604\n" +
		"2026-10-27 02:26:40=devopsy: release exited 0\n" +
		"2026-10-27 02:30:00=devopsy reload: reload of @dev\n" +
		"2026-10-27 02:30:01=" + anchor + "\n" +
		pad + " reloaded\n" +
		"2026-10-27 02:30:09=devopsy: reload exited 0\n" +
		"2026-10-27 02:26:32=" + anchor + "\n" +
		pad + " devopsy: a line before any section\n" +
		"2026-10-27 02:28:00=" + anchor + "\n" +
		pad + " an orphan's line\n" +
		"2026-10-27 02:26:30=" + remote.SnapshotLogAnchor + "\n" +
		pad + "=devopsy: snapshot 20261027022606: mnt/database\n" +
		pad + "=devopsy: snapshot 20261027022606 taken\n" +
		pad + "=devopsy: removing snapshot 20261027010101 (keep 1 release snapshots)\n"
	if got != want {
		t.Errorf("joined:\n%s\nwant:\n%s", got, want)
	}
	// The snapshot log alone (a release cut before its switch, its session's log never saved):
	// its lines before any section shown, at its first section's time.
	got = joinedText(logRows(logReadFiles(map[string]string{
		remote.SnapshotLogFile: "devopsy: a line before\n" + remote.LogSection + "2026-10-27 02:26:30 snapshot.1\nsnapshot 1 taken\n",
	})))
	want = "2026-10-27 02:26:30=" + remote.SnapshotLogAnchor + "\n" + pad + " devopsy: a line before\n" +
		"2026-10-27 02:26:30=" + remote.SnapshotLogAnchor + "\n" + pad + " snapshot 1 taken\n"
	if got != want {
		t.Errorf("the snapshot log alone, joined:\n%s\nwant:\n%s", got, want)
	}
}

// A manual snapshot's tars write the snapshot log, as a release snapshot's do, its session
// following that part (followOutput): --log shows the part right after the take's anchor, which
// names the snapshot log, and a release snapshot's part, which no anchor claims,
// at the end under that same heading.
func TestJoinLogsPutsATakesPartAtItsAnchor(t *testing.T) {
	t.Parallel()
	anchor := remote.LogAnchor
	session := "2026-10-27 02:26:04=devopsy release: release of @dev\n" +
		"2026-10-27 02:26:32=" + anchor + " a1\n" +
		"2026-10-27 02:26:40=devopsy: release exited 0\n" +
		"2026-10-27 02:31:00=devopsy snapshot: snapshot of @dev\n" +
		"2026-10-27 02:31:01=devopsy: taking snapshot 20261027023100 of 20261027022604\n" +
		"2026-10-27 02:31:02=" + remote.SnapshotLogAnchor + " snapshot.20261027023100\n" +
		"2026-10-27 02:31:09=devopsy: snapshot exited 0\n"
	server := remote.LogSection + "2026-10-27 02:26:32 a1\n" +
		"\x1e" + proofToken + ":devopsy: current is now 20261027022604\x1f" + proofToken + "\n"
	snapshot := remote.LogSection + "2026-10-27 02:26:30 snapshot.20261027022606\n" +
		"\x1e" + proofToken + ":devopsy: snapshot 20261027022606 taken\x1f" + proofToken + "\n" +
		remote.LogSection + "2026-10-27 02:31:02 snapshot.20261027023100\n" +
		"\x1e" + proofToken + ":devopsy: snapshot 20261027023100 taken\x1f" + proofToken + "\n"
	got := joinedText(logRows(logReadFiles(map[string]string{
		remote.ProofsFile: proofToken + "\n", remote.LogFile: session, remote.ServerLogFile: server, remote.SnapshotLogFile: snapshot,
	})))
	pad := strings.Repeat(" ", 19)
	want := "2026-10-27 02:26:04=devopsy release: release of @dev\n" +
		"2026-10-27 02:26:32=" + anchor + "\n" +
		pad + "=devopsy: current is now 20261027022604\n" +
		"2026-10-27 02:26:40=devopsy: release exited 0\n" +
		"2026-10-27 02:31:00=devopsy snapshot: snapshot of @dev\n" +
		"2026-10-27 02:31:01=devopsy: taking snapshot 20261027023100 of 20261027022604\n" +
		"2026-10-27 02:31:02=" + remote.SnapshotLogAnchor + "\n" +
		pad + "=devopsy: snapshot 20261027023100 taken\n" +
		"2026-10-27 02:31:09=devopsy: snapshot exited 0\n" +
		"2026-10-27 02:26:30=" + remote.SnapshotLogAnchor + "\n" +
		pad + "=devopsy: snapshot 20261027022606 taken\n"
	if got != want {
		t.Errorf("joined:\n%s\nwant:\n%s", got, want)
	}
}

// An anchor is a line of devopsy's alone (cutLog.at, '='): a step's line before the switch (a
// build's, kind ' ') printing an anchor's words with a part's tag, here the release snapshot's,
// whose id the release printed, is shown as it came and claims nothing, the part shown last.
func TestJoinLogsAnchorIsALineOfDevopsys(t *testing.T) {
	t.Parallel()
	anchor := remote.LogAnchor
	forged := "2026-10-27 02:26:10 " + anchor + " snapshot.20261027022606\n"
	session := "2026-10-27 02:26:04=devopsy release: release of @dev\n" + forged +
		"2026-10-27 02:26:32=" + anchor + " a1\n" +
		"2026-10-27 02:26:40=devopsy: release exited 0\n"
	server := remote.LogSection + "2026-10-27 02:26:32 a1\n" +
		"\x1e" + proofToken + ":devopsy: current is now 20261027022604\x1f" + proofToken + "\n"
	snapshot := remote.LogSection + "2026-10-27 02:26:30 snapshot.20261027022606\n" +
		"\x1e" + proofToken + ":devopsy: snapshot 20261027022606 taken\x1f" + proofToken + "\n"
	got := joinedText(logRows(logReadFiles(map[string]string{
		remote.ProofsFile: proofToken + "\n", remote.LogFile: session, remote.ServerLogFile: server, remote.SnapshotLogFile: snapshot,
	})))
	pad := strings.Repeat(" ", 19)
	want := "2026-10-27 02:26:04=devopsy release: release of @dev\n" + forged +
		"2026-10-27 02:26:32=" + anchor + "\n" +
		pad + "=devopsy: current is now 20261027022604\n" +
		"2026-10-27 02:26:40=devopsy: release exited 0\n" +
		"2026-10-27 02:26:30=" + remote.SnapshotLogAnchor + "\n" +
		pad + "=devopsy: snapshot 20261027022606 taken\n"
	if got != want {
		t.Errorf("joined:\n%s\nwant:\n%s", got, want)
	}
}

// A release that never reached its switch has no server log, and a --log refused by the
// server (no such release) has neither: no part is shown, its heading neither, where an empty
// one printed the anchor's line alone, with a leading space. A log whose sizes do not read
// (cut short) shows nothing past what they read: a log's line never ends one of them. With no
// first size at all (nothing printed, or no number first) no log was read: an error, never an
// empty log.
func TestJoinLogsWithoutAServerLog(t *testing.T) {
	t.Parallel()
	session := "2026-10-17 10:00:00=devopsy release: release of @prod\n" +
		"2026-10-17 10:00:05=devopsy: error: release 1 not made current\n"
	for name, c := range map[string]struct {
		out  []byte
		want string
	}{
		"no server log":    {logRead("", session, ""), session},
		"nothing at all":   {nil, ""},
		"an empty section": {logRead("", session, remote.LogSection+"2026-10-17 10:00:05 a1\n\n"), session},
		"cut short":        {logRead("", session, "")[:len(logRead("", session, ""))-10], ""},
	} {
		if got := joinedText(logRows(c.out)); got != c.want {
			t.Errorf("%s: joined:\n%q\nwant:\n%q", name, got, c.want)
		}
		if _, err := logParts(c.out); (err != nil) != (c.out == nil) {
			t.Errorf("%s: read as %v", name, err)
		}
	}
	for _, out := range []string{"", "devopsy: error: something\n", "x\n0\n0\n"} {
		if _, err := logParts([]byte(out)); err == nil {
			t.Errorf("a log read from %q, which holds no first size", out)
		}
	}
}

// --log with no id during a release, before its switch (no log of its own yet), shows the
// latest log saved and says so, naming the release under way; a release cut off (its pending
// file, no one holding it) is not one under way.
func TestLogDuringARelease(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	id := strings.TrimPrefix(s.current("prod"), "releases/")
	write(t, filepath.Join(s.root, "shop", "prod", "releases", "29990101000000", remote.PendingFile), "", 0o644)
	const says = "release 29990101000000 is under way: its log is saved once it ends, so this is an earlier release's"
	if out, code := s.run(nil, "@prod", "--log"); code != 0 || strings.Contains(out, says) || !strings.Contains(out, "releases/"+id) {
		t.Errorf("--log beside a release cut off (%d):\n%s", code, out)
	}
	// Its pending file's lock held: the probe of it fails.
	bin := filepath.Join(t.TempDir(), "bin")
	write(t, filepath.Join(bin, "flock"), "#!/bin/sh\ncase \"$*\" in \"-n -s 7\") exit 1 ;; esac\nexec "+filepath.Join(filepath.Dir(s.root), "bin", "flock")+" \"$@\"\n", 0o755)
	if out, code := s.run([]string{"PATH=" + bin + ":" + filepath.Join(filepath.Dir(s.root), "bin") + ":/usr/bin:/bin"}, "@prod", "--log"); code != 0 || !strings.Contains(out, "devopsy: "+says+"\n") || !strings.Contains(out, "releases/"+id) {
		t.Errorf("--log during a release (%d):\n%s", code, out)
	}
}

// The server's log ends saying when its part ended and how, written once the session's
// relay of it is done, as a line of the server's devopsy (a frame): an operator gone past the
// switch never sees the release's end, and --log is where it looks. Only where the follow runs
// (a tail that answers --version).
func TestServerLogSaysItsEnd(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	tail := exec.Command("sh", "-c", "tail --version")
	tail.Env = s.env
	if tail.Run() != nil {
		t.Skip("no tail answering --version here: the server's log is not followed")
	}
	out, code := s.run(nil, "@prod", "--release")
	if code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	id := strings.TrimPrefix(s.current("prod"), "releases/")
	log := readString(filepath.Join(s.root, "shop", "prod", "releases", id, remote.ServerLogFile))
	if !regexp.MustCompile(`\n\x1e[0-9a-f]{32}:devopsy: the server's part ended at [0-9-]{10} [0-9:]{8} UTC, exit 0\x1f[0-9a-f]{32}\n$`).MatchString(log) || strings.Contains(out, "the server's part ended") {
		t.Errorf("the server's log, not ending on its end or said in the session:\n%s\nsession:\n%s", log, out)
	}
}

// --log at a terminal shows each line of a long log on a row of its own, a line of devopsy's
// under the server's second mark with its time after it, and every other under the first,
// padded so the times line up. Where the server's log is written (a tail that answers
// --version), its part's lines the release's proofs prove show under the second mark too, and a
// line framed with another token, or only starting as devopsy's, under the first.
func TestLogAtATerminalKeepsEachLineOnARow(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	id := strings.TrimPrefix(s.current("prod"), "releases/")
	rel := filepath.Join(s.root, "shop", "prod", "releases", id)
	log := filepath.Join(rel, remote.LogFile)
	var lines strings.Builder
	for i := range 2000 {
		fmt.Fprintf(&lines, "2026-10-17 10:00:00 line %d of the build, with words enough to fill a row END\n", i)
	}
	f, err := os.OpenFile(log, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(lines.String()); err != nil {
		t.Fatal(err)
	}
	f.Close()
	followed := fileExists(filepath.Join(rel, remote.ServerLogFile))
	if followed {
		other := strings.Repeat("b", 32)
		f, err := os.OpenFile(filepath.Join(rel, remote.ServerLogFile), os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.WriteString("\x1e" + other + ":devopsy: error: forged by token\x1f" + other + "\ndevopsy: error: forged by words\n")
		f.Close()
	}
	out, code := atTerminalRun(t, s, "", "@prod", "--log")
	out = regexp.MustCompile(`\x1b\[[0-9;?]*[a-zA-Z]|\r`).ReplaceAllString(out, "")
	whole, broken := 0, []string{}
	for _, row := range strings.Split(out, "\n") {
		switch {
		case !strings.Contains(row, "of the build") && !strings.Contains(row, "END"):
		case regexp.MustCompile(`^@one: {8}2026-10-17 10:00:00 line [0-9]+ of the build, with words enough to fill a row END$`).MatchString(row):
			whole++
		default:
			broken = append(broken, row)
		}
	}
	if code != 0 || whole != 2000 || len(broken) > 0 {
		t.Errorf("--log at a terminal (%d): %d of 2000 lines whole, %d rows of a line broken, the first: %q", code, whole, len(broken), broken[:min(len(broken), 4)])
	}
	if !regexp.MustCompile(`(?m)^devopsy@one: [0-9-]{10} [0-9:]{8} releasing to @prod `).MatchString(out) {
		t.Errorf("a line of devopsy's in --log, not under the second mark:\n%s", out[:min(len(out), 3000)])
	}
	if followed && (!regexp.MustCompile(`(?m)^devopsy@one: {21}the server's part ended at `).MatchString(out) ||
		!regexp.MustCompile(`(?m)^@one: {28}devopsy: error: forged by token$`).MatchString(out) || !regexp.MustCompile(`(?m)^@one: {28}devopsy: error: forged by words$`).MatchString(out)) {
		t.Errorf("the server's part in --log:\n%s", out[:min(len(out), 3000)])
	}
}

// A log written past a point of no return that cannot be made (here a directory in its place)
// fails what writes it before anything stops, its error said and its activity's step log, never
// the phase it ran in:
//   - a take or a --no-code restore taking its release snapshot, without the snapshot log: a
//     take's tars and a release snapshot's detached tar write there;
//   - a --no-code restore without the server log: its output past its point of no return goes
//     there;
//   - a release taking a release snapshot, without its snapshot log, and a full restore taking
//     one, its locks held from its pick, without its server log: both are made before its
//     stopped pass, current as it was;
//   - a release and a rollback taking none, without their server log: made before they fetch
//     anything, current as it was.
func TestUnmadeLogFailsBeforeAnythingStops(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	// The prepare step (a rollback's too) puts a directory in the place of the log named in
	// told, when there is one.
	told := filepath.Join(s.root, "shop", "prod", "nolog")
	write(t, filepath.Join(s.dot, "commands", "nolog"), "#!/bin/sh\n## Description: takes a log's place once told\n[ ! -e \"$DEVOPSY_PROJECT_DIR/../../../../nolog\" ] || mkdir \"$DEVOPSY_PROJECT_DIR/../../$(cat \"$DEVOPSY_PROJECT_DIR/../../../../nolog\")\"\n", 0o755)
	conf, prod := filepath.Join(s.dot, "config.yaml"), "prod: {}"
	configured := func(snapshots string) {
		next := "prod: {releases: {keep: 5}, " + snapshots + "release: {prepare: [nolog], run: deploy}, rollback: {prepare: [nolog], run: deploy}}"
		write(t, conf, strings.Replace(readString(conf), prod, next, 1), 0o644)
		prod = next
	}
	configured("snapshots: {release: true}, ")
	s.releaseProd(nil)
	taken, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(taken)
	if code != 0 || m == nil {
		t.Fatalf("the first take (%d):\n%s", code, taken)
	}
	// unmade puts a directory in the place of the current release's log file, the other log
	// left a file or none.
	unmade := func(file, other string) {
		dir := filepath.Join(s.root, "shop", "prod", s.current("prod"))
		for _, f := range []string{file, other} {
			if err := os.RemoveAll(filepath.Join(dir, f)); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Mkdir(filepath.Join(dir, file), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	restore := []string{"--snapshots", "restore", m[1], "--no-code", "--yes"}
	for _, c := range []struct {
		kind, log, other string
		args             []string
	}{
		{activity.KindSnapshot, remote.SnapshotLogFile, remote.ServerLogFile, []string{"--snapshot"}},
		{activity.KindRestoreData, remote.SnapshotLogFile, remote.ServerLogFile, restore},
		{activity.KindRestoreData, remote.ServerLogFile, remote.SnapshotLogFile, restore},
	} {
		unmade(c.log, c.other)
		s.logs()
		out, code := s.run(nil, append([]string{"@prod"}, c.args...)...)
		docker, _ := s.logs()
		stopped := strings.TrimSpace(readString(s.log + ".stopped.shop-prod"))
		end := syncEnd(activityLines(t, host), c.kind, "shop/prod")
		if code != 1 || strings.Count(out, "devopsy: error: ") != 1 || strings.Contains(docker, " stop ") || stopped != "" || end == nil || end.Result != activity.ResultFailed || end.Step != "log" {
			t.Errorf("%s without its %s (%d), %q stopped, ended %+v:\n%s\n%s", c.kind, c.log, code, stopped, end, out, docker)
		}
	}
	first := s.current("prod")
	if err := os.RemoveAll(filepath.Join(s.root, "shop", "prod", first, remote.ServerLogFile)); err != nil {
		t.Fatal(err)
	}
	// A second release and a take of it, its code holding the prepare step a full restore runs.
	s.logs()
	released, code := s.run(nil, "@prod", "--release")
	s.waitReleaseTars()
	// The image lock's take, which every fetch starts with, as the fake flock logs it: a release
	// that went live logged it, so its absence below says a fetch never started.
	const imageLock = "\nflock -n -s 8\n"
	if fetched, _ := s.logs(); code != 0 || !strings.Contains(fetched, imageLock) {
		t.Fatalf("the second release (%d), its fetch's take of the image lock not logged as %q:\n%s\n%s", code, imageLock, released, fetched)
	}
	cur := s.current("prod")
	taken, code = s.run(nil, "@prod", "--snapshot")
	m = snapshotID.FindStringSubmatch(taken)
	if code != 0 || m == nil || cur == first {
		t.Fatalf("the second release (%s, was %s) and its take (%d):\n%s", cur, first, code, taken)
	}
	fails := func(what, kind, log string, args ...string) (docker string) {
		t.Helper()
		if log == "" {
			if err := os.Remove(told); err != nil {
				t.Fatal(err)
			}
		} else {
			write(t, told, log, 0o644)
		}
		s.logs()
		out, code := s.run(nil, append([]string{"@prod"}, args...)...)
		// A release snapshot's detached tar, where one started, ends before the setup is swept.
		s.waitReleaseTars()
		docker, _ = s.logs()
		stopped := strings.TrimSpace(readString(s.log + ".stopped.shop-prod"))
		end := syncEnd(activityLines(t, host), kind, "shop/prod")
		if code != 1 || strings.Count(out, "devopsy: error: ") != 1 || s.current("prod") != cur || strings.Contains(docker, " stop ") || strings.Contains(out, "stopping ") || stopped != "" || end == nil || end.Result != activity.ResultFailed || end.Step != "log" {
			t.Errorf("%s (%d), current %s (was %s), %q stopped, ended %+v:\n%s\n%s", what, code, s.current("prod"), cur, stopped, end, out, docker)
		}
		return docker
	}
	// A release taking a release snapshot makes its snapshot log before its stopped pass.
	fails("a release taking a release snapshot without its snapshot log", activity.KindRelease, remote.SnapshotLogFile, "--release")
	// A full restore taking one, its locks held from its pick, makes its server log before it.
	fails("a full restore taking a release snapshot without its server log", activity.KindRestore, remote.ServerLogFile, "--snapshots", "restore", m[1], "--yes")
	// An activation taking none makes its server log before it fetches anything, by the calls
	// logged: a release's fetch, which would pull its images, and a rollback's, which would
	// restore them, never take the image lock.
	configured("")
	if docker := fails("a release taking no release snapshot without its server log", activity.KindRelease, remote.ServerLogFile, "--release"); strings.Contains(docker, imageLock) {
		t.Errorf("a release without its server log started its fetch first:\n%s", docker)
	}
	log := filepath.Join(s.root, "shop", "prod", first, remote.ServerLogFile)
	if err := os.Mkdir(log, 0o755); err != nil {
		t.Fatal(err)
	}
	if docker := fails("a rollback without its target's server log", activity.KindRollback, "", "--rollback", "--yes"); strings.Contains(docker, imageLock) {
		t.Errorf("a rollback without its server log started its fetch first:\n%s", docker)
	}
}

// A part a log gets after a line cut short (a step killed mid-line) starts on a line of its own,
// its section line read as one (logSection): written on the cut line's tail, the part would merge
// into the one before. Each writer of a part checked: a take's (followOutput, which the server
// log's parts share) and a release snapshot's detached tar's, here a --no-code restore's.
func TestLogPartAfterACutLine(t *testing.T) {
	t.Parallel()
	if exec.Command("/bin/sh", "-c", "PATH=/usr/bin:/bin tail --version").Run() != nil {
		t.Skip("no GNU tail: followOutput writes no log")
	}
	s := newSyncSetup(t)
	s.envConfig("prod", "{snapshots: {release: true}}")
	s.releaseProd(nil)
	log := filepath.Join(s.root, "shop", "prod", s.current("prod"), remote.SnapshotLogFile)
	take := func() string {
		t.Helper()
		out, code := s.run(nil, "@prod", "--snapshot")
		m := snapshotID.FindStringSubmatch(out)
		if code != 0 || m == nil {
			t.Fatalf("take (%d):\n%s", code, out)
		}
		return m[1]
	}
	cut := func(text string) {
		t.Helper()
		f, err := os.OpenFile(log, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if _, err := f.WriteString(text); err != nil {
			t.Fatal(err)
		}
	}
	// The part tagged tag of the snapshot log, read as --log reads it.
	part := func(tag string) bool {
		for _, p := range logPartsOf([]byte(readString(log)), nil, "") {
			if p.tag == tag {
				return true
			}
		}
		return false
	}
	first := take()

	cut("a line cut before the take")
	if id := take(); !part("snapshot." + id) {
		t.Errorf("the take's part, after a cut line, has no section line of its own:\n%s", readString(log))
	}

	cut("a line cut before the restore")
	out, code := s.run(nil, "@prod", "--snapshots", "restore", first, "--no-code", "--yes")
	s.waitReleaseTars()
	rs := releaseSnapshots(snapshotPaths{snaps: filepath.Join(s.root, "shop", "prod", "snapshots")})
	if code != 0 || len(rs) != 1 {
		t.Fatalf("a --no-code restore (%d), release snapshots %v:\n%s", code, rs, out)
	}
	if !part("snapshot." + rs[0].id) {
		t.Errorf("release snapshot %s's part, after a cut line, has no section line of its own:\n%s", rs[0].id, readString(log))
	}
}

// A release that does not go live says so, devopsy's error and its exit, even where its failed
// mark cannot be written (a disk with no free inode, as when its log could not be made either):
// the mark's write ended the shell under set -e, its own words the release's last, and the
// operator never told whether anything went live. The release stays out of rollbacks and keep
// unmarked too, still pending.
func TestNotLiveSaysWithoutItsMark(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	before := s.current("prod")
	write(t, filepath.Join(s.dot, "commands", "nope"), "#!/bin/sh\n## Description: fails\nexit 3\n", 0o755)
	s.envConfig("prod", "{release: {prepare: [nope], run: deploy}}")
	bin := filepath.Join(t.TempDir(), "bin")
	write(t, filepath.Join(bin, "touch"), "#!/bin/sh\ncase \"$*\" in *"+remote.FailedFile+"*) echo \"touch: cannot touch '$1': No space left on device\" >&2; exit 1 ;; esac\nexec /usr/bin/touch \"$@\"\n", 0o755)
	var path string
	for _, kv := range s.env {
		if p, ok := strings.CutPrefix(kv, "PATH="); ok {
			path = p
		}
	}
	out, code := s.run([]string{"PATH=" + bin + ":" + path}, "@prod", "--release")
	if code != 3 || s.current("prod") != before || strings.Count(out, "devopsy: error: ") != 1 || !strings.Contains(out, "not made current") || strings.Contains(out, ", marked failed") {
		t.Errorf("a release not made current, its mark not written (%d), current %s (was %s):\n%s", code, s.current("prod"), before, out)
	}
}
