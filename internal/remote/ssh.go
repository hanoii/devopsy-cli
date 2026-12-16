package remote

import (
	"cmp"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/hanoii/devopsy-cli/internal/report"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

// A session with a server (Call): ssh's options, the script's streams to the operator's
// terminal, the gate, the beat.

// Call is one session with a server: Script run with sh -c on Target's host, its streams, and
// how devopsy takes part in it, every option a field. DEVOPSY_SSH_COMMAND replaces "ssh", like
// GIT_SSH_COMMAND (for example "ssh -i key -o UserKnownHostsFile=known_hosts" in CI). Run runs
// it and returns the script's exit code.
type Call struct {
	Target *Target
	Script string
	// Stdin is the script's stdin, the operator's when nil.
	Stdin io.Reader
	// Stdout and Stderr are where the session's streams go, the terminal's when nil (Show), two
	// writers, never one: stderr goes through the session's reader and stdout does not, so one
	// writer would take both at once, from two goroutines.
	Stdout, Stderr io.Writer
	// TTY asks for a terminal (ssh -t), else none (-T).
	TTY bool
	// Log gets both streams too (an activation's, a sync holder's): it stops at SwitchMarker
	// with the anchor of the log the marker names, where --log puts that log's part
	// (followOutput, cutLog.at).
	Log io.Writer
	// Options are ssh's options before SSHOptions, so they win (--shell-host --root's -l root).
	Options []string
	// AlsoNeeds are features this session checks besides its script's (Needs): what later
	// sessions' scripts need (NeedsOf), so a server lacking one refuses before anything changes
	// (an upload checks its activation's: it once refused only at the activation, a pending
	// release and an instance's directory left), and a project's by name (projectFeatures).
	AlsoNeeds []string
	// Gate sends Stdin only once the script prints LockedMarker (lockedGate), holding the
	// release lock: what is sent while it waits would otherwise reach a script whose operator
	// left meanwhile. It carries the heartbeat's line (Heartbeat).
	Gate bool
	// Heartbeat sends the heartbeat's line in front of the script (HeartbeatLine), so the
	// server's devopsy counts its quiet times in the session's beat (a test's shortened one):
	// a gated session's --stdin-guard, a holder's, a push's, an activation's or an export's
	// watcher. Gate implies it.
	Heartbeat bool
	// GateOpened is set once a gated script holds its lock (LockedMarker): what it does from
	// then on may change something, and an interrupt before it changed nothing.
	GateOpened *atomic.Bool
	// Live is set once the session is past its point of no return: devopsy answered its
	// BeatMarker (an activation's, a reload's, a --no-code restore's or a take's disarm, past
	// which the script goes on on its own, before its switch), or, logged, it printed SwitchMarker (its release went
	// live, whatever the release log's cap kept).
	Live *atomic.Bool
	// Switched, logged, is set once it printed SwitchMarker: past its point of no return for
	// sure, where Live set by an answer alone may be an answer lost on its way, the script then
	// cancelling.
	Switched *atomic.Bool
	// ErrorSeen is set once an error the server's devopsy proved on the session's stderr reached
	// the operator, past the switch's marker too.
	ErrorSeen *atomic.Bool
	// Marks are markers of the caller's own (SyncMarker, ImportMarker), as the session's
	// (LockedMarker, BeatMarker, SwitchMarker): a line the session proved that starts with one
	// is taken out of stderr, and its function called with the rest. An unproven one is plain
	// output.
	Marks map[string]func(rest string)
	// Beat is the pipe devopsy keeps open with a heartbeat as the session's stdin: a
	// BeatMarker line the script prints is answered with a byte on it at once.
	Beat io.Writer
	// Relay names the server whose rows the session's server passes on (a sync's push, its
	// child's: RelayName): the operator's stream keeps their marks.
	Relay string
	// NoInterrupt is for a session devopsy ends itself on InterruptSignals (a sync's holder
	// and push, which must end in order: the push, then abort to the holder; a forward): its
	// ssh ignores them, which a terminal (Ctrl-C, a closed one), timeout(1) or a job's cancel
	// send to the whole group, so the session never ends first and reads as a connection
	// lost; its context's cancel is SIGKILL, which no state of ssh outlives or dumps a core
	// on, the terminal's mode put back after it (ssh killed at a passphrase prompt leaves its
	// echo off), and its output cut once silent for OutputWait past ssh's end. Its caller takes
	// InterruptSignals. Never a new process group instead: ssh asking at the terminal (a host
	// key, a passphrase) would stop on SIGTTIN.
	//
	// Its ssh shares a connection already up but never starts one (ControlMaster=no): a master
	// born of it would ignore the signals for its whole life. An ssh that does not keep the
	// ignores (a ControlMaster's mux client, which takes them whatever it inherited; a Go
	// program as DEVOPSY_SSH_COMMAND, for SIGTERM) ends of the caller's own signal, its 255
	// seen first, so a session that ends 255 waits up to InterruptGrace for Interrupted. A 255
	// within InterruptGrace of an interrupt its caller took is that interrupt's end, returned
	// as InterruptedExit.
	NoInterrupt bool
	// Steered is for a session that goes on past an interrupt, devopsy still steering it, and
	// makes it a NoInterrupt one (a sync's holder and push, a watched activation, an import): it gets a
	// connection of its own (ControlPath=none), never a mux client's, so a signal to the
	// group never ends it before devopsy does. A ProxyJump through a hop that shares
	// connections still does: the hop's ssh -W is a mux client no option of devopsy's reaches.
	Steered bool
	// Interrupted is the interrupts the caller took: ctx's Done when nil (a caller whose
	// context its signals cancel, which kills the session).
	Interrupted *Interrupts
	// Silence is the runner's clock (a release's, a sync's, for every session it opens): the
	// session is open on it, under its address as typed, while ssh runs, and every byte ssh
	// hands devopsy on either stream is heard, a marker's included.
	Silence *report.Silence
}

// SSHAllowPasswordEnv, set to anything but 0 or false, lets a session ask
// for a password: SSHOptions refuse one otherwise.
const SSHAllowPasswordEnv = "DEVOPSY_SSH_ALLOW_PASSWORD"

// SSHOptions go before every session's own arguments, after
// DEVOPSY_SSH_COMMAND, whose own options come first on the command line
// (SSHCommand) and so win: ssh keeps the first value of each.
// No password unless SSHAllowPasswordEnv: a devopsy server takes keys only,
// so a prompt means a missing key, and it would come in the middle of a
// release's sessions, or with a child's services stopped for a sync. A
// passphrase and a new host key are still asked for. Then connectOptions.
func SSHOptions() []string {
	// devopsy's sessions never need the host's port forwardings from
	// ~/.ssh/config: each one would try to bind them again, and warn that
	// they are in use while another session (or the user's own) holds them.
	opts := []string{"-o", "ClearAllForwardings=yes"}
	if v := os.Getenv(SSHAllowPasswordEnv); v == "" || v == "0" || strings.EqualFold(v, "false") {
		opts = append(opts, "-o", "PasswordAuthentication=no", "-o", "KbdInteractiveAuthentication=no")
	}
	// Never the operator's agent, whatever an ssh config says (a Host *
	// with ForwardAgent yes): a session's user, a project user's above
	// all, would reach every server its keys open. --ssh-option, before
	// these, is how a person asks for it.
	opts = append(opts, "-o", "ForwardAgent=no")
	return append(opts, connectOptions()...)
}

// connectOptions bound every session's connection, the operator's and the
// parent's to a child (ChildSSH): a host out of reach fails in 30
// seconds, not after the TCP timeout (a log's save once waited minutes
// with nobody to tell, a sync with the parent's services stopped); and a
// keepalive, since a session can stay quiet for long (a sync's holder for
// the whole copy, an export's data pausing) and a NAT or firewall dropping
// it would abort a sync halfway, or leave a push writing into a child
// already restored. Every 3 beats of the heartbeat (HeartbeatEvery: 15
// seconds), 3 missed ending it, so the end-to-end tests' shorter beat
// keeps the order between the push's silence, the operator noticing and
// the holder's silence.
func connectOptions() []string {
	return []string{"-o", "ConnectTimeout=30", "-o", "ServerAliveInterval=" + strconv.Itoa(3*int(HeartbeatEvery().Seconds())), "-o", "ServerAliveCountMax=3"}
}

// Run runs the session, ended when ctx is done: ssh gets SIGTERM, which closes the session, and
// SIGKILL after SSHKillDelay (a NoInterrupt session's SIGKILL at once); its output is cut then
// too, should something it started still hold it.
func (c Call) Run(ctx context.Context) (int, error) {
	c.NoInterrupt = c.NoInterrupt || c.Steered
	t, script, stdin, stdout, stderr, tty, log, extra := c.Target, c.Script, c.Stdin, c.Stdout, c.Stderr, c.TTY, c.Log, c.Options
	ttyFlag := "-T"
	if tty {
		ttyFlag = "-t"
	}
	// The script's needs, read from the script alone: the lines added below are values, the
	// operator's command among them, never a script's own words.
	also := c.AlsoNeeds
	if !tty {
		// The session sends its token: a server's devopsy that would not take it out lacks this.
		also = append(also[:len(also):len(also)], ProvenLinesFeature)
	}
	needs := needsLine(script, also...)
	if c.Gate || c.Heartbeat {
		script = HeartbeatLine() + script
	}
	script = sessionExports(t, os.Getenv("NO_COLOR") != "") + script
	if Color {
		script = ColorEnv + "=1; export " + ColorEnv + "\n" + script
	}
	if os.Getenv(FeatureCheckEnv) == "warn" {
		// Exported: the server's own devopsy calls check the same way.
		script = "export " + FeatureCheckEnv + "=warn\n" + script
	}
	script = needs + proofHead(tty) + script
	// extra first: ssh keeps the first value, so a session's own option
	// (--shell-host --root's -l root) wins over SSHOptions.
	args := append(append(append(append(extra[:len(extra):len(extra)], c.connection()...), SSHOptions()...), ttyFlag), SSHArgs(t.Host)...)
	args = append(args, "sh -c "+Quote(script))
	if Trace != nil {
		// As ssh gets them, but devopsy's own options and the script.
		Trace.Debug("ssh " + strings.Join(append(append(extra[:len(extra):len(extra)], ttyFlag), SSHArgs(t.Host)...), " "))
		Trace.Trace("running:\n" + strings.TrimRight(script, "\n"))
	}

	cmd := SSHCommand(args...)
	if ctx.Done() != nil {
		cmd = SSHCommandContext(ctx, args...)
	}
	if c.NoInterrupt {
		// ssh keeps an inherited SIG_IGN for InterruptSignals: a signal to the group reaches
		// devopsy alone, which ends the session in its order. The cancel is SIGKILL: SIGQUIT,
		// which ssh's client loop takes as SIGTERM, kills a connecting ssh or a mux client
		// with a core dump.
		if sh, err := exec.LookPath("sh"); err == nil {
			cmd.Args = append([]string{"sh", "-c", ignoreInterrupts + `exec "$@"`, "sh"}, cmd.Args...)
			cmd.Path = sh
		}
		if ctx.Done() != nil {
			var killed atomic.Bool
			cmd.Cancel = func() error {
				killed.Store(true)
				return cmd.Process.Kill()
			}
			if term, err := os.OpenFile("/dev/tty", os.O_RDWR, 0); err == nil {
				defer term.Close()
				if mode, err := report.SaveTerminalMode(int(term.Fd())); err == nil {
					defer func() {
						// The line a prompt killed never ended, as it would on a signal it
						// caught.
						if killed.Load() && mode.Restore() {
							_, _ = term.WriteString("\n")
						}
					}()
				}
			}
		}
	}
	cmd.Stdin = stdin
	if stdin == nil {
		cmd.Stdin = os.Stdin
	}
	// The terminal gets the session's lines as Show writes them; a caller's own writer
	// (parsed output) and the log get them as they are. Never a tty session: the user types
	// there, its terminal is the command's own, and the server's tty colors it anyway.
	out, errw, shown := sessionWriters(t, stdout, stderr, tty, isTerminal, Color, report.TTY(), c.Relay)
	sink := report.AsSink(errw)
	// A logged session (an activation, a sync's holder) gets both streams logged until its
	// switch (SwitchMarker), where --log puts the part of the log the marker names (followOutput),
	// and the log ends with that log's anchor there (cutLog.at). Other sessions stay a plain
	// passthrough: a shell's typing, an export's data.
	var found []mark
	if log != nil {
		lg := &cutLog{w: report.AsSink(log)}
		sink = report.Sinks(sink, lg)
		out = io.MultiWriter(out, lg)
		found = append(found, mark{SwitchMarker, func(tag string) {
			lg.at(tag)
			if c.Live != nil {
				c.Live.Store(true)
			}
			if c.Switched != nil {
				c.Switched.Store(true)
			}
		}})
	}
	// A session whose script asks for a byte (BeatMarker, Beat) gets one at once on its stdin:
	// the server's watcher disarms on it, so a live session goes on in a round trip.
	if c.Beat != nil {
		found = append(found, mark{BeatMarker, func(string) {
			// Past the point of no return only once the byte went out: one that could not be
			// written (the pipe closed by a first Ctrl-C) never reaches the watcher, which then
			// cancels.
			if _, err := c.Beat.Write([]byte{0}); err == nil && c.Live != nil {
				c.Live.Store(true)
			}
		}})
	}
	// A gated session (Gate) sends stdin only once the script holds the release lock: what is
	// sent while it waits would otherwise reach a script whose operator left meanwhile.
	var open chan struct{}
	if c.Gate {
		open = make(chan struct{})
		var once sync.Once
		found = append(found, mark{LockedMarker, func(string) {
			once.Do(func() {
				if c.GateOpened != nil {
					c.GateOpened.Store(true)
				}
				close(open)
			})
		}})
	}
	for prefix, fn := range c.Marks {
		found = append(found, mark{prefix, fn})
	}
	if len(found) > 0 {
		sink = &marks{next: sink, found: found}
	}
	// An error devopsy said on the session's stderr, past the switch too: the caller knows it
	// reached the operator (ErrorSeen).
	if c.ErrorSeen != nil {
		sink = &errorWatch{next: sink, seen: c.ErrorSeen}
	}
	// The session's stderr is read apart by the session's proof (report.ProofReader), inside the
	// runner's clock (Silence), which hears every byte: what the server's devopsy proved goes on
	// as its lines, every other byte as it came, and only a proven line is a marker. Not a tty
	// session's, whose terminal is its command's own.
	var proof *report.ProofReader
	if tty {
		// Never logged nor marked: the terminal's files as they are.
		cmd.Stdout, cmd.Stderr = out, errw
	} else {
		proof = report.NewProofReader(leakSink(sink))
		cmd.Stdout, cmd.Stderr = out, proof
	}
	if c.Gate {
		// An *os.File, so Wait never waits on a copy that never starts.
		r, w, err := os.Pipe()
		if err != nil {
			return 1, err
		}
		defer r.Close()
		src := cmd.Stdin
		cmd.Stdin = r
		stop := make(chan struct{})
		defer close(stop)
		go func() {
			defer w.Close()
			select {
			case <-open:
				_, _ = io.Copy(w, src)
			case <-stop:
			case <-ctx.Done():
			}
		}()
	}
	// Outermost, around the proof's reader, so every byte is heard, proven or not, a marker's
	// too: a marker is the script's sign of life, a line right behind it.
	if c.Silence != nil {
		h := c.Silence.Open(TypedAddress(t))
		defer h.Close()
		cmd.Stdout, cmd.Stderr = h.Writer(cmd.Stdout), h.Writer(cmd.Stderr)
	}
	var err error
	ended := time.Now()
	if c.NoInterrupt {
		ended, err = runDrained(cmd)
	} else {
		err = cmd.Run()
	}
	if proof != nil {
		proof.Flush()
	}
	if shown != nil {
		shown.Flush()
	}
	code, err := exitOf(ctx, cmd, err)
	if c.NoInterrupt && code == 255 && err == nil && c.Interrupted.near(ctx, ended) {
		code = InterruptedExit
	}
	return code, err
}

// Interrupts are the interrupts a caller took, for its sessions (Call's Interrupted).
type Interrupts struct {
	mu   sync.Mutex
	last time.Time
	next chan struct{}
}

// NewInterrupts is a caller's interrupts, none taken yet.
func NewInterrupts() *Interrupts { return &Interrupts{next: make(chan struct{})} }

// Took says the caller took an interrupt now.
func (i *Interrupts) Took() {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.last = time.Now()
	close(i.next)
	i.next = make(chan struct{})
}

// Taken says whether the caller took one.
func (i *Interrupts) Taken() bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	return !i.last.IsZero()
}

// near says whether the caller takes an interrupt within InterruptGrace of ended, ssh's end,
// either side: a session's 255 of the caller's own signal comes milliseconds before or after
// it. nil is ctx's Done.
func (i *Interrupts) near(ctx context.Context, ended time.Time) bool {
	next := ctx.Done()
	if i != nil {
		i.mu.Lock()
		last := i.last
		next = i.next
		i.mu.Unlock()
		if !last.IsZero() && last.Sub(ended).Abs() <= InterruptGrace {
			return true
		}
	}
	select {
	case <-next:
		return true
	case <-time.After(time.Until(ended.Add(InterruptGrace))):
		return false
	}
}

// InterruptedExit is the exit of a session its caller's interrupt ended (NoInterrupt), as
// devopsy's own for an interrupt.
const InterruptedExit = 130

// exitOf is a session's exit code from cmd's run, its error err.
func exitOf(ctx context.Context, cmd *exec.Cmd, err error) (int, error) {
	if ee, ok := err.(*exec.ExitError); ok {
		// ssh killed by a signal devopsy did not send (its context's): the
		// connection is gone as for ssh's own 255, and is said the same.
		if ee.ExitCode() == -1 && ctx.Err() == nil {
			return 255, nil
		}
		return ee.ExitCode(), nil
	}
	// A session its cancel found already ending: its own exit, never the context's error.
	if err != nil && ctx.Err() != nil && errors.Is(err, ctx.Err()) && cmd.ProcessState != nil && cmd.ProcessState.Success() {
		return 0, nil
	}
	if err != nil {
		return 1, err
	}
	return 0, nil
}

// connection is the session's own options for a connection a ControlMaster shares
// (NoInterrupt, Steered).
func (c Call) connection() []string {
	switch {
	case c.NoInterrupt && c.Steered:
		return []string{"-o", "ControlPath=none"}
	case c.NoInterrupt:
		return []string{"-o", "ControlMaster=no"}
	}
	return nil
}

// InterruptGrace is how long a NoInterrupt session that ends 255 waits for its caller's
// interrupt: under load, a caller's own signal comes milliseconds after the 255 of an ssh that
// ended of it.
var InterruptGrace = 250 * time.Millisecond

// InterruptSignals are what devopsy takes as an interrupt, the ones a terminal (Ctrl-C, a
// closed one), timeout(1) or a job's cancel send: a NoInterrupt session's ssh ignores them.
var InterruptSignals = []os.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP}

// ignoreInterrupts is sh's trap of InterruptSignals, ignored.
var ignoreInterrupts = func() string {
	names := make([]string, len(InterruptSignals))
	for i, sig := range InterruptSignals {
		names[i] = strings.TrimPrefix(unix.SignalName(sig.(syscall.Signal)), "SIG")
	}
	return "trap '' " + strings.Join(names, " ") + "; "
}()

// LockedMarker is the line a gated script (Call.Gate) prints on stderr
// once it holds the release lock. Why: a session cut while its script
// waits for the lock (Ctrl-C, a drop) left its data in the server's pipe,
// and the script went on with it once the lock came (a release uploaded
// after devopsy said nothing changed, a removal done); sent only now, it
// never comes, and the script stops on an empty or silent stdin.
const LockedMarker = "devopsy-internal-locked"

// lockedGate prints LockedMarker; with ack it then takes the "go" a
// gated session sends (AckInput), under --stdin-guard's bound, and
// without it runs undo (a lock to give back) and fails. A removal takes
// it once it holds every lock it waits for, the image lock included.
// With ack, a script ignores SIGPIPE from its start to its gate
// (untilAckGate), so a marker that cannot be written (the session gone)
// leaves the gate's read to find the session gone, its undo run; the
// gate gives SIGPIPE back.
func lockedGate(ack bool, undo string) string {
	s := framedLines(LockedMarker) + `
`
	if ack {
		s = framedLines(LockedMarker) + ` || :
lg_ack=$(devopsy ` + StdinGuardFlag + `) && [ "$lg_ack" = go ] || { ` + undo + `devopsy --say error "the session ended while this waited for the locks: nothing changed"; exit 1; }
trap - PIPE
`
	}
	return s
}

// untilAckGate is what every script with a gate taking an ack (lockedGate with ack) runs once
// its operation started (act_start), up to that gate, which undoes it: SIGPIPE ignored, so a
// session gone while it waits for its locks is the gate's to find, cancelled, never a death at a
// line it writes; a line that cannot reach the session fails, as --say does.
const untilAckGate = `trap '' PIPE
`

// AckInput is a gated session's stdin when the script takes no data
// (lockedGate with ack).
const AckInput = "go\n"

// InputEnd is the line a gated session's data ends with (GatedInput):
// data that may be empty (no variable to inherit) needs it to tell a
// complete one from a session cut before sending anything.
const InputEnd = "devopsy-internal-end"

// GatedInput is data for gatedRead: its lines, then InputEnd.
func GatedInput(data string) string {
	if data != "" && !strings.HasSuffix(data, "\n") {
		data += "\n"
	}
	return data + InputEnd + "\n"
}

// gatedRead defines gated_read: prints LockedMarker (the lock held), then
// reads stdin through --stdin-guard's bound and prints it, requiring
// GatedInput's end line, which it takes off; without it (the session gone
// while the script waited) it fails having printed nothing. Its caller
// holds what it prints in a shell variable (v=$(gated_read), a plain
// assignment, whose status set -e sees), never in a file: one beside the
// environment's files, left by a cut session, would be linked into every
// later release (activation.links).
var gatedRead = `gated_read() {
  ` + framedLines(LockedMarker) + `
  gr_in=$(devopsy ` + StdinGuardFlag + `) || gr_in=
  if [ "$(printf '%s\n' "$gr_in" | tail -n 1)" != ` + InputEnd + ` ]; then
    devopsy --say error "the session ended while this waited for the release lock: nothing changed"
    exit 1
  fi
  printf '%s\n' "$gr_in" | sed '$d'
}
`

// BeatMarker is the line a script prints on stderr when its watcher waits
// for the session's next byte before it disarms (<armed>.next, waitBeat):
// past a sync holder's lock wait, right before an activation's switch,
// and before a reload's, a --no-code restore's or a take's point of no
// return (a take's past its stopped pass).
// Why: a
// live session and one that died silently look the same until a byte
// comes, and the next heartbeat would take up to a beat; devopsy answers
// the marker at once, so only a silent session waits, until its quiet
// time ends it as gone. Once per session.
const BeatMarker = "devopsy-internal-beat"

// waitBeat takes the watcher's armed file to <armed>.next, asks for a byte
// (BeatMarker) and waits until the watcher disarms it on the session's next
// byte (.off) or takes it as gone (.fired, its SIGTERM on the way), then
// runs gone in the second case, and when the watcher had fired already.
// Without a heartbeat, the plain disarm. $ws_armed set. A watcher that
// never answers (killed outright) is taken for a session gone once every
// quiet time is past, two beats more: the script takes the file itself,
// so one that wakes late cannot signal it, and sets ws_own, its own end
// then the operation's (act_end).
func waitBeat(gone string) string {
	return `if [ -n "${` + HeartbeatEnv + `:-}" ]; then
  if mv "$ws_armed" "$ws_armed.next" 2>/dev/null; then
    ` + framedLines(BeatMarker) + ` || true
    ws_n=$(( ${` + HeartbeatEnv + `} * ` + strconv.Itoa(HolderQuietBeats+2) + ` * 5 ))
    while [ -e "$ws_armed.next" ] && [ "$ws_n" -gt 0 ]; do sleep 0.2; ws_n=$((ws_n - 1)); done
    ! mv "$ws_armed.next" "$ws_armed.fired" 2>/dev/null || ws_own=1
    [ -e "$ws_armed.off" ] || ` + gone + `
  else
    ` + gone + `
  fi
elif ! mv "$ws_armed" "$ws_armed.off" 2>/dev/null; then
  ` + gone + `
fi
`
}

// SSHOptionsEnv holds the operator's --ssh-option values, one key=value a
// line: set by the first devopsy, read by every ssh it and the devopsy
// calls it nests start (a project command's), on this machine only.
const SSHOptionsEnv = "DEVOPSY_INTERNAL_SSH_OPTIONS"

// SSHOptionArgs are the -o arguments of SSHOptionsEnv's value v.
func SSHOptionArgs(v string) []string {
	var args []string
	for _, o := range strings.Split(v, "\n") {
		if o != "" {
			args = append(args, "-o", o)
		}
	}
	return args
}

// SSHCommand is ssh with args, or DEVOPSY_SSH_COMMAND, which replaces
// "ssh" like GIT_SSH_COMMAND, with them, the operator's --ssh-option
// values between the two (SSHOptionsEnv): after the variable's own, so
// those win, and before every caller's, ssh -G's included, so what ssh
// resolves is what the sessions use.
func SSHCommand(args ...string) *exec.Cmd {
	args = append(SSHOptionArgs(os.Getenv(SSHOptionsEnv)), args...)
	if custom := os.Getenv("DEVOPSY_SSH_COMMAND"); custom != "" {
		// exec: signals reach the command itself, never only a shell
		// around it (a cancel would leave the session open, a kill
		// would read as the shell's 137).
		return exec.Command("sh", append([]string{"-c", "exec " + custom + ` "$@"`, "sh"}, args...)...)
	}
	return exec.Command("ssh", args...)
}

// SSHKillDelay is how long an ssh ended by its context has to exit before
// SIGKILL, and its output to close after it exits.
var SSHKillDelay = 2 * time.Second

// SSHCommandContext is SSHCommand ended by ctx: SIGTERM, which closes the
// session, then SIGKILL after SSHKillDelay.
func SSHCommandContext(ctx context.Context, args ...string) *exec.Cmd {
	plain := SSHCommand(args...)
	cmd := exec.CommandContext(ctx, plain.Path, plain.Args[1:]...)
	cmd.Err = plain.Err
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = SSHKillDelay
	return cmd
}

// Shown is how the operator's stdout and stderr show the streams of a session with a server
// (Show): Out and Err to write them to, Flush once the session ends.
type Shown struct {
	Out, Err io.Writer
	streams  []*report.Stream
	painted  []*report.ColorWriter
}

// Show is how a session with t's server shows on the operator's stdout and stderr: at a terminal
// as a stream each of the one report.Terminal, every row marked with the server (MarkName, apart
// from a sync's other server's, MarkApart), escaped, colored with Color; through a pipe as it
// came (a dump's bytes), painted alone with Color forced (report.Painted).
func Show(t *Target) *Shown {
	return show(t, os.Stdout, os.Stderr, isTerminal, Color, ColorForced, report.TTY(), "")
}

// ColorForced says colors are forced where there is no terminal (cli.ColorForced, no
// NO_COLOR): only then is a server's stream into a pipe or a file painted (report.Painted).
var ColorForced bool

// MarkPad is the width every stream's mark takes at least: a sync's two servers' marks alike.
var MarkPad int

var (
	markMu    sync.Mutex
	markNames = map[*Target]string{}
)

// MarkApart marks the rows of a sync's two servers, a and b, apart where their names would mark
// them alike (report.MarkNamesApart, two hosts of one domain), and alike wide (MarkPad).
func MarkApart(a, b *Target) {
	na, nb := report.MarkNamesApart(MarkName(a), MarkName(b))
	markMu.Lock()
	markNames[a], markNames[b] = na, nb
	markMu.Unlock()
	MarkPad = max(report.MarkWidth(na), report.MarkWidth(nb))
}

// markOf is the name t's rows are marked with: MarkApart's, else MarkName.
func markOf(t *Target) string {
	markMu.Lock()
	defer markMu.Unlock()
	if n, ok := markNames[t]; ok {
		return n
	}
	return MarkName(t)
}

func isTerminal(f *os.File) bool { return term.IsTerminal(int(f.Fd())) }

// show is Show on out and err, either nil for none, the stream at a terminal keeping the marks of
// the rows a relay of that name passes on (report.Stream.Relays), none for "".
func show(t *Target, out, err *os.File, terminal func(*os.File) bool, color, forced bool, tt *report.Terminal, relay string) *Shown {
	s := &Shown{}
	pick := func(f *os.File) io.Writer {
		switch {
		case f == nil:
			return nil
		case terminal(f):
			st := tt.Stream(f, markOf(t), MarkPad, color, func() int { return termWidth(f) })
			if relay != "" {
				st.Relays(relay)
			}
			s.streams = append(s.streams, st)
			return st
		case forced:
			// A dump into a file, typed at a terminal, lands as it was.
			c := report.Painted(f)
			s.painted = append(s.painted, c)
			return c
		}
		return f
	}
	s.Out, s.Err = pick(out), pick(err)
	return s
}

// sessionWriters are what a session's stdout and stderr write to: a caller's writer as it is
// (parsed output, a file, a pipe), but the operator's own stream (nil) and any file that is a
// terminal through show, so no session that is not -t writes to the operator's terminal unmarked.
// A -t session's terminal is its command's own: nil there is the operator's stream as it is.
func sessionWriters(t *Target, stdout, stderr io.Writer, tty bool, terminal func(*os.File) bool, color bool, tt *report.Terminal, relay string) (out, errw io.Writer, shown *Shown) {
	out, errw = stdout, stderr
	if tty {
		return cmp.Or[io.Writer](out, os.Stdout), cmp.Or[io.Writer](errw, os.Stderr), nil
	}
	shownFile := func(w io.Writer, std *os.File) *os.File {
		if w == nil {
			return std
		}
		if f, ok := w.(*os.File); ok && terminal(f) {
			return f
		}
		return nil
	}
	outF, errF := shownFile(stdout, os.Stdout), shownFile(stderr, os.Stderr)
	if outF == nil && errF == nil {
		return out, errw, nil
	}
	shown = show(t, outF, errF, terminal, color, ColorForced, tt, relay)
	if outF != nil {
		out = shown.Out
	}
	if errF != nil {
		errw = shown.Err
	}
	return out, errw, shown
}

// Flush writes what the writers hold, and ends the server's rows.
func (s *Shown) Flush() {
	for _, c := range s.painted {
		c.Flush()
	}
	for _, st := range s.streams {
		st.Flush()
	}
}

// termWidth is f's columns, 0 when unknown.
func termWidth(f *os.File) int {
	w, _, err := term.GetSize(int(f.Fd()))
	if err != nil {
		return 0
	}
	return w
}

// RelayName is the name a sync's push relays its child's rows under (report.NewRelay), from the
// child's address as the operator named it: its login dropped.
func RelayName(address string) string {
	return cmp.Or(WithoutUser(address), "child")
}

// MarkName is the name a session's rows are marked with: the alias as typed, else the server's
// host alone, as ServerRef names it, with no login, port or colon.
func MarkName(t *Target) string {
	if t == nil {
		return "server"
	}
	if t.Alias != "" {
		return t.Alias
	}
	if dest, _, ok := ParseServer(t.Host); ok {
		return WithoutUser(dest)
	}
	return "server"
}
