package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// What every data flow on a server shares: devopsy's own output streams, interrupts and the
// session's watch, docker's runs.

func isExecutable(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0
}

func exitCode(err error) int {
	var ee *exec.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &ee):
		return ee.ExitCode()
	}
	report.SayErr(report.InfoLevel, err)
	return 1
}

// errOut is stderr for what syncs, --export and --import run: never an
// *os.File, so commands write to a pipe devopsy drains and never die of a
// broken pipe when the session that called devopsy is gone (they would
// leave services stopped).
var errOut = &quietWriter{w: os.Stderr}

// childRelay is what a child's server says to a sync's push on its parent's: each row marked
// with the child (its address as the operator named it, remote.RelayName) by a relay that
// errOut's own lines go through too (report.Relay), so a row the child left unended is ended
// before the parent's next line; the operator's terminal then marks the parent's and escapes both
// (report.Stream), so a row the child wrote reads @<parent>: @<child>: and never as the parent's
// own. nil on one server: the child's server is this one.
var childRelay = sync.OnceValue(func() *report.Relay {
	if os.Getenv(remote.SyncToEnv) == "" {
		return nil
	}
	r := report.NewRelay(rawQuiet{errOut}, remote.RelayName(os.Getenv(remote.SyncToTargetEnv)))
	errOut.mu.Lock()
	errOut.relay = r
	errOut.mu.Unlock()
	return r
})

// childOut is errOut for a session's stdout on a child's server (an --sync-exec's, a spool's):
// the relay, its rows marked; errOut itself on one server.
func childOut() io.Writer {
	if r := childRelay(); r != nil {
		return r
	}
	return errOut
}

// childStream is the stderr of one session on a child's server (childErr), flushed once its
// process was waited for: what may still be a frame held to then is let go.
type childStream interface {
	io.Writer
	Flush()
}

// childErr is a new childStream for one session on a child's server: read apart by that session's
// own token, which the child's devopsy announces first (--sync-child), its plain bytes relayed as
// the child's rows and its devopsy's proven lines passed on as relayed lines of this session's
// (childSink), never as this devopsy's own. On one server, errOut itself: the child's devopsy
// says its lines in this session, with its token (syncExecEnv).
func childErr() childStream {
	r := childRelay()
	if r == nil {
		return unflushed{errOut}
	}
	return report.NewProofReader(childSink{r})
}

// unflushed is a writer that holds nothing as a childStream.
type unflushed struct{ io.Writer }

func (unflushed) Flush() {}

// childSink takes what one session on a child's server said, read apart by its token (childErr):
// its bytes relayed as the child's rows, a line its devopsy proved passed on proven as a relayed
// line of this session's (quietWriter.relayed), the relay's mark first.
type childSink struct{ r *report.Relay }

func (c childSink) Write(p []byte) (int, error) { return c.r.Write(p) }
func (c childSink) Proven(line string)          { errOut.relayed(c.r, line) }
func (c childSink) Relayed(line string)         { errOut.relayed(c.r, line) }

// quietWriter never fails, and also appends to a file once the session
// is gone (keep): what restores the parent's services then has a reader.
// With a relay (childErr), its writes are the relaying server's own.
// With the session's token (proof), it proves devopsy's own lines
// (report.Prover, Own): framed on the session, plain in the file.
type quietWriter struct {
	w     io.Writer
	mu    sync.Mutex
	file  *os.File
	relay *report.Relay
	proof string
	// plain is the file's copy of what passes as it came, with the frames of a devopsy this one
	// started taken out by the session's token (proofEnv): the file is other users' to read.
	plain io.Writer
	// open says the file's last row is unended.
	open bool
}

// Own writes text, devopsy's own lines, framed with the session's token
// (report.Frames) to the session alone, and as it is to the file (line):
// a frame holds the token, which the file's other readers must never see.
// Without a token it writes nothing, and the Logger writes text as before.
func (q *quietWriter) Own(text string) bool {
	q.mu.Lock()
	token, r := q.proof, q.relay
	q.mu.Unlock()
	if token == "" {
		return false
	}
	q.line(r, report.Frames(token, text, false), text)
	return true
}

// line writes one of devopsy's lines with the session's token, its own or one it relays: frames
// to the session alone and text, its words, to the file, each after what ends the row left open
// there (a child's through the relay r, nil for none; any row in the file), and through a relay
// in one write under its lock, so no byte of the child's comes between.
func (q *quietWriter) line(r *report.Relay, frames [][]byte, text string) {
	write := func(pre string) {
		if pre != "" {
			_, _ = io.WriteString(q.w, pre)
		}
		for _, f := range frames {
			_, _ = q.w.Write(f)
		}
		q.mu.Lock()
		defer q.mu.Unlock()
		if q.plain == nil {
			return
		}
		if q.open {
			text = "\n" + text
		}
		_, _ = io.WriteString(q.plain, text)
		q.open = !strings.HasSuffix(text, "\n")
	}
	if r == nil {
		write("")
		return
	}
	r.OwnLine(write)
}

// relayed writes line, one a child's server's devopsy proved, through r: with the session's token
// a relayed frame of r's mark and the line (report.Frames), to the session alone, and the same
// text to the file; without one the line as a row of the child's, as any of its bytes. A relayed
// frame is never this devopsy's own line: its reader shows it under both marks.
func (q *quietWriter) relayed(r *report.Relay, line string) {
	q.mu.Lock()
	token := q.proof
	q.mu.Unlock()
	if token == "" {
		_, _ = r.Write([]byte(line + "\n"))
		return
	}
	text := r.Mark() + line
	q.line(r, report.Frames(token, text, true), text+"\n")
}

// Unwrap is the writer q writes to: a logger on q speaks on the terminal that is (report).
func (q *quietWriter) Unwrap() io.Writer { return q.w }

func (q *quietWriter) Write(p []byte) (int, error) {
	q.mu.Lock()
	r := q.relay
	q.mu.Unlock()
	if r != nil {
		_, _ = r.Own().Write(p)
		return len(p), nil
	}
	return q.raw(p)
}

// pipeBuf is the most one write to a pipe puts in whole on Linux (PIPE_BUF), where servers run:
// no other writer's bytes land inside it.
const pipeBuf = 4096

// raw is Write past the relay: p's whole lines in writes of at most pipeBuf each, a line longer
// than that in one alone, and an unended tail at once (wholeLines), so a frame a child wrote whole
// reaches the session whole whatever else writes to it, and progress output is never held.
func (q *quietWriter) raw(p []byte) (int, error) {
	for rest := p; len(rest) > 0; {
		n := wholeLines(rest, pipeBuf)
		_, _ = q.w.Write(rest[:n])
		rest = rest[n:]
	}
	q.mu.Lock()
	if q.plain != nil && len(p) > 0 {
		_, _ = q.plain.Write(p)
		q.open = p[len(p)-1] != '\n'
	}
	q.mu.Unlock()
	return len(p), nil
}

// wholeLines is how much of p one write takes: its whole lines up to max bytes, else its first line
// whole however long, or all of p when it holds no newline.
func wholeLines(p []byte, max int) int {
	if i := bytes.LastIndexByte(p[:min(len(p), max)], '\n'); i >= 0 {
		return i + 1
	}
	if i := bytes.IndexByte(p, '\n'); i >= 0 {
		return i + 1
	}
	return len(p)
}

// close lets go of the file: what its reader still holds (a line whose end never came) is
// written to it as it came first.
func (q *quietWriter) close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if r, ok := q.plain.(*report.ProofReader); ok {
		r.Flush()
	}
	if q.file != nil {
		_ = q.file.Close()
	}
	q.file, q.plain = nil, nil
}

// rawQuiet is a quietWriter's writer past its relay, the relay's own.
type rawQuiet struct{ q *quietWriter }

func (r rawQuiet) Write(p []byte) (int, error) { return r.q.raw(p) }

// keep sends what follows to $base/.devopsy-sync.log too, like the
// holder does on the child when nobody reads the session any more: the
// caller says why, after it.
func (q *quietWriter) keep(base string) {
	trimSyncLog(filepath.Join(base, syncLog))
	f, err := os.OpenFile(filepath.Join(base, syncLog), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		return
	}
	q.mu.Lock()
	q.file, q.plain, q.open = f, f, false
	if q.proof != "" {
		q.plain = report.NewProofReader(report.AsSink(f)).Token(q.proof)
	}
	q.mu.Unlock()
}

// keptOnCut is ctx, cancelled only once what follows goes to base's log
// too (keep), and said so: a word said where the cancel lands (a copy's
// entry cut) otherwise races the switch, and goes to the session nobody
// reads any more. stop ends the watch.
func keptOnCut(ctx context.Context, base string) (context.Context, func()) {
	kept, cancel := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			errOut.keep(base)
			report.Warn(time.Now().UTC().Format("2006-01-02 15:04:05") + ": the sync's session is gone: restoring what was stopped")
			cancel()
		case <-done:
		}
	}()
	return kept, func() { close(done); cancel() }
}

// trimSyncLog keeps the last remote.SyncLogLines lines of the log at
// path once it has more: every sync whose session went appends to it.
// The holder's shell does the same (remote's trimSyncLog).
func trimSyncLog(path string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	lines := strings.SplitAfter(strings.TrimSuffix(string(data), "\n"), "\n")
	if len(lines) <= remote.SyncLogLines {
		return
	}
	lines = lines[len(lines)-remote.SyncLogLines:]
	if os.WriteFile(path+".tmp", []byte(strings.Join(lines, "")+"\n"), 0o644) == nil {
		_ = os.Rename(path+".tmp", path)
	}
}

// syncLog is the holder's and the push's log for what happened after the
// operator's devopsy was gone, in the environment's directory.
const syncLog = ".devopsy-sync.log"

// trace says a command devopsy runs on a server, at debug level.
func trace(args []string) { report.Debug("running '" + strings.Join(args, " ") + "'") }

// interruptible cancels its context on interruptSignals and SIGPIPE (the session gone), so a
// sync stops copying and restores its services instead of dying.
func interruptible() (context.Context, func()) {
	return interruptibleBy(append(interruptSignals(), syscall.SIGPIPE)...)
}

// interruptibleSession is interruptible without SIGPIPE, for a command whose session devopsy
// ends itself (NoInterrupt: a gated session, the upload, --forward's): a write failing into
// a pipe to its ssh is that ssh's end, which the command tells by its exit.
func interruptibleSession() (context.Context, func()) {
	return interruptibleBy(interruptSignals()...)
}

// interruptibleBy cancels its context on the signals given.
func interruptibleBy(signals ...os.Signal) (context.Context, func()) {
	ctx, cancel := context.WithCancel(context.Background())
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, signals...)
	go func() {
		select {
		case sig := <-sigs:
			cancel()
			// At -v, when it is taken: a test waits for it there.
			report.Debug("interrupted by " + sig.String())
		case <-ctx.Done():
		}
	}()
	return ctx, func() { signal.Stop(sigs); cancel() }
}

// interruptSignals are what devopsy takes as an interrupt (remote.InterruptSignals, which a
// NoInterrupt session's ssh ignores), but a hangup ignored when devopsy started (nohup): it
// stays ignored, since signal.Notify would undo that, and the command was asked to outlive
// its terminal.
func interruptSignals() []os.Signal {
	if hangupIgnored {
		return slices.DeleteFunc(slices.Clone(remote.InterruptSignals), func(s os.Signal) bool { return s == syscall.SIGHUP })
	}
	return slices.Clone(remote.InterruptSignals)
}

// catchSignals has sigs caught and dropped, never ignored: devopsy goes on past them, and what
// it execs or starts has them at their default again (an exec resets a caught signal, and keeps
// an ignored one ignored).
func catchSignals(sigs ...os.Signal) {
	signal.Notify(make(chan os.Signal, 1), sigs...)
}

// hangupIgnored is whether devopsy started with SIGHUP ignored, read before any Notify.
var hangupIgnored = signal.Ignored(syscall.SIGHUP)

// errInterrupted is the error of a step its signal ended (a cancel, the
// watcher's SIGTERM, the session gone).
var errInterrupted = errors.New("interrupted")

// sessionEnded marks an error as its session's end (its data cut short, a silence past the quiet
// time, no answer to a marker), said in its own words and exiting 1, never 130: an operation
// ended by it is cancelled where nothing changed yet (resultOf), as by errInterrupted.
type sessionEnded struct{ error }

func (e sessionEnded) Unwrap() error { return e.error }

// cutWords are what a gated session's caller says of it: failed, what did not happen when
// its script failed (for example "could not remove @vm1:prod"), said with the code; before its
// script held its lock, cut there or the session lost, nothing (for example "nothing
// removed"); past it, left, what it may have left, with remedies, the way on.
type cutWords struct {
	failed, nothing, left string
	remedies              []report.Remedy
}

// gatedSession runs script on t as a gated session (remote.Call's Gate: its stdin goes once
// the script holds its lock), its stdout to stdout, and devopsy, not ssh, takes Ctrl-C
// (NoInterrupt). It says nothing itself and returns the error its caller fails on (failErr):
//   - a Ctrl-C or SIGTERM, exit 130: before the script held its lock "interrupted:
//     <cut.nothing>", past it "interrupted" with cut.left and its remedies;
//   - a lost session (255): cut.nothing before the lock, cut.left and its remedies past it;
//   - a script that failed, its code kept: cut.failed, said above when the server's error
//     reached the operator (sessionFailed).
func gatedSession(t *remote.Target, script string, stdin io.Reader, stdout io.Writer, cut cutWords) (int, error) {
	ctx, stop := interruptibleSession()
	defer stop()
	var opened, seen atomic.Bool
	code, err := remote.Call{Target: t, Script: script, Stdin: stdin, Stdout: stdout, Gate: true, GateOpened: &opened, ErrorSeen: &seen, NoInterrupt: true}.Run(ctx)
	switch {
	case ctx.Err() != nil && !opened.Load():
		return 130, fmt.Errorf("%w: %s", errInterrupted, cut.nothing)
	case ctx.Err() != nil:
		f := report.Wrapf(cut.remedies, "%w", errInterrupted)
		f.Details = []string{cut.left}
		return 130, f
	case err != nil:
		return code, err
	case code == sshLost && !opened.Load():
		return code, &cli.ExitError{Code: sshLost, Err: errors.New(lostSays(t, "", cut.nothing))}
	case code == sshLost:
		return code, &cli.ExitError{Code: sshLost, Err: &report.Failure{Msg: lostSays(t, "", cut.left), Remedies: cut.remedies}}
	case code != 0:
		return code, &cli.ExitError{Code: code, Err: sessionFailed(seen.Load(), fmt.Sprintf("%s (%d)", cut.failed, code))}
	}
	return 0, nil
}

// parentCheck runs a sync's or --inherit's check of the parent p (script), its stdout to out:
// a refusal its script says, the check's own failure said once (sessionFailed).
func parentCheck(p *remote.Target, script string, out io.Writer) error {
	var seen atomic.Bool
	code, err := remote.Call{Target: p, Script: script, Stdin: bytes.NewReader(nil), Stdout: out, ErrorSeen: &seen}.Run(context.Background())
	if err != nil {
		return err
	}
	if code != 0 {
		return sessionFailed(seen.Load(), fmt.Sprintf("could not check @%s (%d)", targetRef(p), code))
	}
	return nil
}

// sessionFailed is the operator's word on a session that failed, msg: said above (saidAbove,
// info) when an error of the server's reached the operator (remote.Call's ErrorSeen, said),
// else its own error, which says the command fails.
func sessionFailed(said bool, msg string) error {
	if said {
		return saidAbove{msg: msg}
	}
	return errors.New(msg)
}

// failInherit fails the command on inheritVars' err, with what did not happen (cut.nothing),
// the words the caller gave inheritVars; an interrupt and a lost session as gatedSession said
// them.
func failInherit(err error, cut cutWords) int {
	var e *cli.ExitError
	if errors.Is(err, errInterrupted) || errors.As(err, &e) && e.Code == sshLost {
		return failErr(err)
	}
	return failErr(fmt.Errorf("inherit: %w: %s", err, cut.nothing))
}

// interrupted is err, or errInterrupted once ctx ended, whatever err
// says then: what the step ran under ctx (docker, zstd, rsync) was
// killed with it and says only "signal: killed", which reads as a fault
// of the data. Every interruptible step's failure goes through it, so a
// cancel always says "interrupted" and what did not happen.
func interrupted(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return errInterrupted
	}
	return err
}

// watchSession cancels ctx when stdin reaches EOF: devopsy keeps the push
// session's stdin open (SyncWatchEnv), so EOF means the session is gone.
// Without it, a silent copy would only notice at its next write. With
// devopsy's heartbeat, a silence (heartbeatQuiet) means it too: a
// connection that died silently.
func watchSession(ctx context.Context) context.Context {
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		_, _ = readQuiet(os.Stdin, heartbeatQuiet(), func([]byte) error { return nil })
		cancel()
	}()
	return ctx
}

// dockerRun runs docker run args as the container c, removed when ctx
// ends: killing the docker client alone leaves its container running.
func dockerRun(ctx context.Context, c container, args ...string) error {
	return dockerRunIO(ctx, c, nil, nil, args...)
}

// dockerOut runs docker args and returns its output.
func dockerOut(ctx context.Context, args ...string) (string, error) {
	trace(append([]string{"docker"}, args...))
	cmd := exec.CommandContext(ctx, "docker", args...)
	ran := dockerSaying(cmd, "docker", os.Environ())
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), ran(err)
}

// removeIfThere removes path, nothing when it is gone.
func removeIfThere(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
