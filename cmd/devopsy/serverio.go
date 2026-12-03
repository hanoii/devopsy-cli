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

// sessionProof is the token of the session this devopsy runs in on a server, "" for none: its
// own lines go framed with it (errOut, --say), so the operator tells them from a step's.
var sessionProof string

// takeProof takes the session's token out of the environment (remote.ProofEnv), a token only as
// 32 hex digits, for errOut and --say: nothing this devopsy runs or execs gets it.
func takeProof() {
	token, set := os.LookupEnv(remote.ProofEnv)
	if !set {
		return
	}
	os.Unsetenv(remote.ProofEnv)
	if report.ValidToken(token) {
		sessionProof = token
		errOut.mu.Lock()
		errOut.proof = token
		errOut.mu.Unlock()
	}
}

// childErr is errOut for what a child's server says to a sync's push on its parent's (both of a
// session's streams, an --sync-exec's included): each row marked with the child (its address as
// the operator named it, remote.RelayName) by a relay that errOut's own lines go through too
// (report.Relay), so a row the child left unended is ended before the parent's next line; the
// operator's terminal then marks the parent's and escapes both (report.Stream), so a row the
// child wrote reads @<parent>: @<child>: and never as the parent's own. On one server, errOut
// itself: the child's server is this one.
var childErr = sync.OnceValue(func() io.Writer {
	if os.Getenv(remote.SyncToEnv) == "" {
		return errOut
	}
	r := report.NewRelay(rawQuiet{errOut}, remote.RelayName(os.Getenv(remote.SyncToTargetEnv)))
	errOut.mu.Lock()
	errOut.relay = r
	errOut.mu.Unlock()
	return r
})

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
}

// Own writes text, devopsy's own lines, framed with the session's token
// (report.Frames) to the session alone, and as it is to the file: a frame
// holds the token, which the file's other readers must never see. Without
// a token it writes nothing, and the Logger writes text as before.
func (q *quietWriter) Own(text string) bool {
	q.mu.Lock()
	token, r := q.proof, q.relay
	q.mu.Unlock()
	if token == "" {
		return false
	}
	var session io.Writer = q.w
	if r != nil {
		session = r.OwnTo(q.w)
	}
	for _, f := range report.Frames(token, text, false) {
		_, _ = session.Write(f)
	}
	q.mu.Lock()
	if q.file != nil {
		_, _ = q.file.Write([]byte(text))
	}
	q.mu.Unlock()
	return true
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

// raw is Write past the relay.
func (q *quietWriter) raw(p []byte) (int, error) {
	_, _ = q.w.Write(p)
	q.mu.Lock()
	if q.file != nil {
		_, _ = q.file.Write(p)
	}
	q.mu.Unlock()
	return len(p), nil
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
	q.file = f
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

// hangupIgnored is whether devopsy started with SIGHUP ignored, read before any Notify.
var hangupIgnored = signal.Ignored(syscall.SIGHUP)

// errInterrupted is the error of a step its signal ended (a cancel, the
// watcher's SIGTERM, the session gone).
var errInterrupted = errors.New("interrupted")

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
		return saidAbove{msg}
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
	cmd.Stderr = errOut
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

// removeIfThere removes path, nothing when it is gone.
func removeIfThere(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
