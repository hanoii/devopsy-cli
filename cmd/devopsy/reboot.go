package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/setup"
)

// rebootBackBound is how long --reboot waits for the server to come back, rebootTryEvery how
// often it asks, rebootTryBound how long one try may take: keepalives alone would let a
// session the shutdown caught hang for minutes.
const (
	rebootBackBound = waitBound
	rebootTryEvery  = 2 * time.Second
	rebootTryBound  = 10 * time.Second
)

// rebootDownBound is how long the act holds the locks for the shutdown to end it, once systemd
// took the reboot.
const rebootDownBound = 2 * time.Minute

// rebootTryOptions are a try's own: a short connect, so a server still down fails fast, and no
// master connection a config shares, which the reboot left dead.
var rebootTryOptions = []string{"-o", "ConnectTimeout=5", "-o", "ControlPath=none"}

// rebootLook is what --reboot's look finds, for its prompt.
type rebootLook struct {
	Hostname string `json:"hostname"`
	Running  int    `json:"running"`
	// Required is the system's restart flag (remote.RebootRequired), Packages what it names.
	Required bool     `json:"reboot_required,omitempty"`
	Packages []string `json:"packages,omitempty"`
	// Projects are the deploy user's projects, UserProjects the project users': names the
	// operator knows the server by, beside its hostname.
	Projects     []string `json:"projects,omitempty"`
	UserProjects []string `json:"user_projects,omitempty"`
}

// runReboot implements devopsy @<server> --reboot [--yes]: a look session refuses what would
// refuse the reboot and finds the server's hostname, which is typed to go on; an act session
// decides everything again and asks systemd for the reboot; then devopsy waits for the server
// to answer on a new boot (awaitBoot). --yes runs the act alone. The act's stdout lines decide
// how it ended, never the session's exit: the reboot cuts it.
func runReboot(t *remote.Target, args []string) int {
	yes := false
	for _, a := range args {
		if a != "--yes" && a != "-y" {
			return usage(t, cli.UsageError{Flag: "--reboot", Word: a})
		}
		yes = true
	}
	refused := func(out string) int {
		refuseProjectUser(t, out, "reboot the server", "--reboot")
		return 1
	}
	if !yes {
		var out bytes.Buffer
		code, err := remote.Call{Target: t, Script: remote.RebootScript(t, "look"), Stdin: bytes.NewReader(nil), Stdout: &out}.Run(context.Background())
		if err != nil {
			return failErr(err)
		}
		if code == remote.AskedAsProjectUser {
			return refused(out.String())
		}
		if code != 0 {
			return code
		}
		var look rebootLook
		if err := json.Unmarshal(out.Bytes(), &look); err != nil {
			return failErr(fmt.Errorf("the server's devopsy answered what this one cannot read: %w", err))
		}
		what, details := rebootWhat(t, look)
		if err := typeToGoOn(what, details, typed{"this server's hostname", look.Hostname}, "nothing rebooted", false, yesFix(commandWith(nil), false)); err != nil {
			return failErr(err)
		}
	}
	var out bytes.Buffer
	code, err := remote.Call{Target: t, Script: remote.RebootScript(t, "act"), Stdin: bytes.NewReader(nil), Stdout: &out}.Run(context.Background())
	if code == remote.AskedAsProjectUser {
		return refused(out.String())
	}
	end := readRebootAct(out.Bytes())
	switch {
	case end.failed:
		return 1
	case end.bootID == "":
		if err != nil {
			return failErr(err)
		}
		if code == sshLost {
			report.Say(report.ErrorLevel, lostSays(t, "", "the reboot may have been asked there"), nil,
				remote.SeeHint(targetRef(t), "whether it was", "--server-info"))
			return code
		}
		if code == 0 {
			return fail("the server's devopsy ended the reboot without a word of it")
		}
		return code
	}
	if end.asked {
		report.Info(end.hostname + " reboots")
	} else {
		report.Info(end.hostname + " may reboot: the session was cut before devopsy could tell whether systemd took it")
	}
	if err := awaitBoot(context.Background(), report.Default(), end, rebootBackBound, rebootTryEvery, bootTry(t)); err != nil {
		return failErr(err, remote.SeeHint(targetRef(t), "what it runs, once it answers", "--server-info"))
	}
	noteRebooted(t, end.pid)
	return 0
}

// noteRebooted writes the server's rebooted note once it answered on its new boot, under the
// act's line (its pid), in a session of its own, bounded and silent: optional (act_try), its
// failure no failure of the reboot's, which went.
func noteRebooted(t *remote.Target, pid int) {
	if pid == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), rebootTryBound)
	defer cancel()
	_, _ = remote.Call{Target: t, Script: remote.RebootedScript(t, pid), Stdin: bytes.NewReader(nil), Stdout: io.Discard, Stderr: io.Discard, Options: rebootTryOptions}.Run(ctx)
}

// rebootWhat is what --reboot's prompt says it does, with the projects there and what the
// reboot cuts as its details.
func rebootWhat(t *remote.Target, look rebootLook) (string, []string) {
	what := "this reboots " + look.Hostname + " (" + t.Host + "): "
	switch look.Running {
	case 0:
		what += "no container runs there"
	case 1:
		what += "its running container stops, and comes back once Docker starts if it has a restart policy"
	default:
		what += "its " + strconv.Itoa(look.Running) + " running containers stop, and those with a restart policy come back once Docker starts"
	}
	if look.Required {
		what += "; it takes what waits for a reboot (" + remote.RebootRequired
		if len(look.Packages) > 0 {
			what += ", for " + strings.Join(look.Packages, ", ")
		}
		what += ")"
	}
	return what, projectLines(look.Projects, look.UserProjects, "the reboot")
}

// rebootEnd is what the act's stdout said: the boot it left, its hostname and its pid (whose
// line its rebooted note goes under, 0 from a devopsy that says none) once it was about to ask,
// asked once systemd took it, failed once it said an error of its own after.
type rebootEnd struct {
	bootID, hostname string
	pid              int
	asked, failed    bool
}

// readRebootAct reads the act's stdout lines (remote.RebootBoot and the rest), a line cut by
// the reboot ignored.
func readRebootAct(out []byte) rebootEnd {
	var e rebootEnd
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		switch {
		case (len(f) == 3 || len(f) == 4) && f[0] == remote.RebootBoot:
			e.bootID, e.hostname = f[1], f[2]
			if len(f) == 4 {
				e.pid, _ = strconv.Atoi(f[3])
			}
		case len(f) == 1 && f[0] == remote.RebootAsked:
			e.asked = true
		case len(f) == 1 && f[0] == remote.RebootFailed:
			e.failed = true
		}
	}
	return e
}

// bootTry is one try of awaitBoot's on t: the boot id the server answers, ok false when it
// does not answer, within rebootTryBound. What ssh says of a server still down goes nowhere.
func bootTry(t *remote.Target) func(context.Context) (string, bool) {
	return func(ctx context.Context) (string, bool) {
		ctx, cancel := context.WithTimeout(ctx, rebootTryBound)
		defer cancel()
		var out bytes.Buffer
		code, err := remote.Call{Target: t, Script: remote.BootIDScript, Stdin: bytes.NewReader(nil), Stdout: &out, Stderr: io.Discard, Options: rebootTryOptions}.Run(ctx)
		id := strings.TrimSpace(out.String())
		if err != nil || code != 0 || id == "" || strings.ContainsAny(id, " \n") {
			return "", false
		}
		return id, true
	}
}

// awaitBoot waits, bounded and said, for the server end left to answer on another boot,
// asking try every so often; a try that gets no answer goes on waiting. At the bound it says
// what the last try saw: the first tries see the old boot on a server going down, so only the
// last tells one that did not reboot from one that does not answer.
func awaitBoot(ctx context.Context, log *report.Logger, end rebootEnd, bound, every time.Duration, try func(context.Context) (string, bool)) error {
	lastAnswered := false
	err := (boundedWait{what: end.hostname + " to come back", bound: bound, every: every}).wait(ctx, log, func() (bool, error) {
		id, ok := try(ctx)
		lastAnswered = ok
		return ok && id != end.bootID, nil
	})
	var ended waitEnded
	if !errors.As(err, &ended) {
		return err
	}
	if lastAnswered {
		return fmt.Errorf("%s still runs since the same boot after %s: it did not reboot", end.hostname, boundWords(bound))
	}
	return fmt.Errorf("%s did not answer in %s since its reboot", end.hostname, boundWords(bound))
}

// runRebootStep implements the hidden RebootStepFlag look|act [<seconds>], as the deploy user
// on the server: both refuse what would refuse the reboot, logind's block inhibitors among it;
// look prints what the prompt says (rebootLook) and changes nothing; act asks logind for the
// reboot (rebootAsk), as root through the util image, holding the release and setup locks
// until the shutdown ends it or seconds (rebootDownBound by default) did.
func runRebootStep(args []string) int {
	if len(args) == 0 || len(args) > 2 || !slices.Contains([]string{"look", "act"}, args[0]) {
		return usage(nil, cli.WordsError(remote.RebootStepFlag, args, "look|act", "[<seconds>]"))
	}
	down := rebootDownBound
	if len(args) == 2 {
		n, err := strconv.Atoi(args[1])
		if err != nil || n <= 0 || args[0] != "act" {
			return usage(nil, cli.UsageError{Flag: remote.RebootStepFlag + " " + args[0], Word: args[1], Usage: remote.RebootStepFlag + " look|act [<seconds>]"})
		}
		down = time.Duration(n) * time.Second
	}
	look := args[0] == "look"
	// The act's one line (goLine), written as its end is certain, before it is said: a refusal
	// refused, a failure failed in its step, nothing rebooted by either; the look writes none.
	line := func(result, step string) {
		if look {
			return
		}
		goLine(activity.KindReboot, result, func(l *activity.Line) {
			if result != activity.ResultOK {
				l.Step, l.Exit = step, new(int)
				*l.Exit = 1
			}
		})
	}
	h := setupHost{root: os.Getenv(remote.HostRootEnv)}
	r, err := remote.ReleaseSettings()
	if err != nil {
		line(activity.ResultFailed, "settings")
		return failErr(err)
	}
	// Root's own shell is the way in, by the session's address where it carries one.
	asRoot := report.Offer(report.Fix, "reboot it as root, in root's shell:", remote.ServerCommand(sessionServer(), "--shell-host --root"))
	d := dockerInfo()
	if d.Error != "" {
		line(activity.ResultFailed, "docker")
		report.Say(report.ErrorLevel, "Docker's daemon does not answer, and devopsy reboots the server through it: nothing rebooted", []string{d.Error}, asRoot)
		return 1
	}
	if refusals := hostRefusals(h, d, "a reboot goes through"); len(refusals) > 0 {
		line(activity.ResultRefused, "")
		for _, rf := range refusals {
			msg, remedies := refusalWords(rf)
			report.Say(report.ErrorLevel, msg+": nothing rebooted", nil, append(remedies, asRoot)...)
		}
		return 1
	}
	inhibitors, logind := logindInhibitors()
	if len(blockers(inhibitors)) > 0 {
		line(activity.ResultRefused, "")
		blocked(inhibitors)
		return 1
	}
	if !look {
		// Readied before any lock: a build holds none.
		if err := ensureUtilImageSaying(context.Background(), "building "+remote.UtilImage+", which the reboot runs as root through", "docker"); err != nil {
			line(activity.ResultFailed, "image")
			report.SayErr(report.ErrorLevel, fmt.Errorf("%w: nothing rebooted", err), asRoot)
			return 1
		}
	}
	hold, busy, err := holdServer(r.Root, holdHow{Setup: true, Look: look})
	if err != nil {
		line(activity.ResultFailed, "hold")
		return failErr(fmt.Errorf("%w: nothing rebooted", err))
	}
	if busy != "" {
		line(activity.ResultRefused, "")
		report.Say(report.ErrorLevel, busy+": nothing rebooted", nil, report.Fix("run --reboot again once it ends"))
		return 1
	}
	defer hold.release()
	hostname, _ := os.Hostname()
	bootID := bootIDOf(h)
	if bootID == "" || hostname == "" {
		line(activity.ResultFailed, "boot")
		return fail("devopsy cannot read this server's hostname or boot id, which tell it came back: nothing rebooted")
	}
	if look {
		l := rebootLook{Hostname: hostname}
		if ids, err := exec.Command("docker", "ps", "-q").Output(); err == nil {
			l.Running = len(strings.Fields(string(ids)))
		}
		l.Required, l.Packages = rebootFlag(h.root)
		l.Projects, l.UserProjects = projectNames(r.Root)
		if err := json.NewEncoder(os.Stdout).Encode(l); err != nil {
			return failErr(err)
		}
		return 0
	}
	fmt.Println(remote.RebootBoot, bootID, hostname, os.Getpid())
	gate := h.path(setup.ShutdownGate)
	// Every way the act ends with the server still up (the reboot not asked, or asked and not
	// come by the bound, a signal at any point: a session lost, Ctrl-C) opens the gate it closed,
	// before it says anything: a write to a session gone fails, and nothing else may keep it
	// closed. A stop since closed it as its own, which a shutdown then takes on. The signals are
	// taken before it closes, the close and a signal's end one at a time, so a signal during
	// the close still opens it.
	closed := false
	act := newActEnd(func() {
		if closed && !shuttingDown() {
			if err := openRebootGate(gate); err != nil {
				holdNotEnded(report.Default(), "", err)
			}
		}
	})
	// A write to a session gone fails, never ends the act: SIGPIPE taken, not ignored, which its
	// root run would inherit.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
	// The shutdown's gate holds every new operation off from here to the start after the boot,
	// so the environments' locks let go: the shutdown's stop would wait for them. The setup's
	// stays held, which the gate does not hold off. Where no start follows (the boot unit not
	// enabled), the gate stays as it is and the locks held, as with no gate.
	if exists(h.path(setup.ShutdownGateDir)) {
		var err error
		act.locked(func() { closed, err = closeForReboot(gate, h.path(setup.BootUnitLink)) })
		if err == nil {
			hold.releaseEnvs()
		}
	}
	// What the run says goes into its error, so stdout keeps the act's lines alone.
	var said bytes.Buffer
	run := rebootAsk(h, logind)
	run.Stderr = &said
	// The shutdown's TERM to the session may come before the run returns: held off until the
	// act's lines are written, then let end it.
	act.hold()
	// A run that failed while systemd shuts down took the reboot: Docker went down under it.
	if err := run.runReady(context.Background(), os.Stderr, func(err error) error { return err }); err != nil && !shuttingDown() {
		act.reopen()
		// A block taken since the check is logind's refusal, said by who holds it.
		again, _ := logindInhibitors()
		if len(blockers(again)) > 0 {
			line(activity.ResultRefused, "")
			blocked(again)
		} else {
			line(activity.ResultFailed, "ask")
			// What the reboot said, else its exit.
			why := cmp.Or(report.OnOneLine(said.String()), report.OnOneLine(err.Error()))
			report.Say(report.ErrorLevel, "the reboot was not asked: "+why, nil, asRoot)
		}
		act.tell(remote.RebootFailed)
		act.let()
		return 1
	}
	line(activity.ResultOK, "")
	act.tell(remote.RebootAsked)
	act.let()
	// The setup's lock, and the environments' where no gate holds them off, stay held until the
	// shutdown ends this session: nothing starts in between.
	_ = (boundedWait{what: "the server to go down", bound: down, every: time.Second}).wait(context.Background(), report.Default(), func() (bool, error) { return false, nil })
	// A shutdown longer than the bound (a container's long stop) goes on: the operator's wait
	// follows it.
	if shuttingDown() {
		return 0
	}
	act.reopen()
	activityLog().Append(activityLine(activity.KindStillUp, activity.PhaseNote))
	report.Say(report.ErrorLevel, "the reboot was asked, and the server is still up after "+boundWords(down), nil, asRoot)
	act.tell(remote.RebootFailed)
	return 1
}

// actEnd is the reboot act's one handler of devopsy's interrupts (interruptSignals), taken
// before it closes the shutdown's gate: a signal ends the act as it would have, its exit 128 and
// the signal's number, once open ran (opening the gate it closed on a server still up); one
// caught while held (the root run, until the act's lines are written) ends it at let instead:
// nothing it holds off is lost, and nothing runs past it. open runs one at a time with what
// locked runs (the gate's close). A signal before the act told how it ended (tell) says the
// reboot was not asked, with RebootFailed: the operator, still connected, would otherwise wait
// for a boot that does not come.
type actEnd struct {
	mu     sync.Mutex
	open   func()
	held   bool
	caught os.Signal
	told   bool
	// out takes the act's lines, log what it says.
	out io.Writer
	log *report.Logger
}

func newActEnd(open func()) *actEnd {
	a := &actEnd{open: open, out: os.Stdout, log: report.Default()}
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, interruptSignals()...)
	go func() {
		sig := <-sigs
		a.mu.Lock()
		if a.held {
			a.caught = sig
			a.mu.Unlock()
			return
		}
		a.end(sig)
	}()
	return a
}

// end exits as sig would have once ended ran, a.mu held.
func (a *actEnd) end(sig os.Signal) {
	os.Exit(a.ended(sig))
}

// ended runs open, says the reboot was not asked where the act told nothing yet, and returns the
// exit sig would have given, a.mu held.
func (a *actEnd) ended(sig os.Signal) int {
	a.open()
	if !a.told {
		a.log.SayErr(report.ErrorLevel, fmt.Errorf("%w: nothing rebooted", errInterrupted))
		fmt.Fprintln(a.out, remote.RebootFailed)
	}
	if s, ok := sig.(syscall.Signal); ok {
		return 128 + int(s)
	}
	return 1
}

// tell writes line, the act's last (remote.RebootAsked or RebootFailed), one at a time with a
// signal's end, which then says nothing more.
func (a *actEnd) tell(line string) {
	a.locked(func() {
		fmt.Fprintln(a.out, line)
		a.told = true
	})
}

// hold holds a signal off until let.
func (a *actEnd) hold() {
	a.locked(func() { a.held = true })
}

// let ends the act on a signal caught while held, else lets the next one end it at once.
func (a *actEnd) let() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.held = false
	if a.caught != nil {
		a.end(a.caught)
	}
}

// reopen runs open, one at a time with a signal's end.
func (a *actEnd) reopen() {
	a.locked(a.open)
}

// locked runs f one at a time with a signal's end.
func (a *actEnd) locked(f func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	f()
}

// rebootAsk is the act's root run: logind's Reboot where logind answers (logind), so its
// inhibitors hold, a delay one holding the shutdown off while its holder finishes (an install
// under way), and systemctl reboot where it does not, with no inhibitor to hold. busctl
// fails with logind's own words rather than falling back to systemd's reboot job, as
// systemctl does on any of logind's errors. Where the host's dbus-daemon applies AppArmor's
// rules (its kernel's features/dbus), Docker's profile refuses the container the system bus,
// so the run goes without it.
func rebootAsk(h setupHost, logind bool) hostRun {
	if !logind {
		// systemctl refuses a command from a chroot without SYSTEMD_IGNORE_CHROOT, exiting 0.
		return hostRun{PID: true, Script: "SYSTEMD_IGNORE_CHROOT=1 exec systemctl reboot"}
	}
	_, err := os.Stat(h.path("/sys/kernel/security/apparmor/features/dbus"))
	return hostRun{PID: true, Unconfined: err == nil, Script: "exec busctl call " + logindManager + " Reboot b false"}
}

// logindManager is logind's manager object, as busctl names it.
const logindManager = "org.freedesktop.login1 /org/freedesktop/login1 org.freedesktop.login1.Manager"

// inhibitor is one of logind's inhibitors (ListInhibitors): What it holds off (shutdown,
// sleep, colon-separated), Who and Why as its holder said, Mode block or delay.
type inhibitor struct{ What, Who, Why, Mode string }

// logindInhibitors are logind's inhibitors, as any user may list them, and whether logind
// answered at all: without it, nothing is inhibited.
func logindInhibitors() ([]inhibitor, bool) {
	out, err := exec.Command("busctl", append([]string{"--json=short", "call"}, append(strings.Fields(logindManager), "ListInhibitors")...)...).Output()
	if err != nil {
		return nil, false
	}
	return parseInhibitors(out), true
}

// parseInhibitors reads ListInhibitors' a(ssssuu) from busctl's JSON, its one value an array
// of structs, each an array of its fields.
func parseInhibitors(out []byte) []inhibitor {
	var v struct {
		Data [][][]any `json:"data"`
	}
	if json.Unmarshal(out, &v) != nil || len(v.Data) == 0 {
		return nil
	}
	var is []inhibitor
	for _, f := range v.Data[0] {
		if len(f) < 4 {
			continue
		}
		s := make([]string, 4)
		for i := range s {
			s[i], _ = f[i].(string)
		}
		is = append(is, inhibitor{What: s[0], Who: s[1], Why: s[2], Mode: s[3]})
	}
	return is
}

// blocked says each inhibitor that blocks a shutdown as an error, the reboot refused, and
// whether there was one: logind refuses the reboot while it holds, root's included.
func blocked(is []inhibitor) bool {
	bs := blockers(is)
	for _, i := range bs {
		report.Say(report.ErrorLevel, i.Who+" holds off a shutdown ("+i.Why+"), which logind refuses while it holds: nothing rebooted", nil,
			report.Fix("run --reboot again once it ends"))
	}
	return len(bs) > 0
}

// blockers are the inhibitors of is that block a shutdown, which logind refuses a reboot for.
func blockers(is []inhibitor) []inhibitor {
	var out []inhibitor
	for _, i := range is {
		if i.Mode == "block" && slices.Contains(strings.Split(i.What, ":"), "shutdown") {
			out = append(out, i)
		}
	}
	return out
}

// shuttingDown says whether the system is on its way down, as any user may ask it: systemd
// stopping it, or logind preparing the shutdown while a delay inhibitor holds it off, the
// system still running then.
func shuttingDown() bool {
	// It exits non-zero for every state but running, stopping among them: its words decide.
	out, _ := exec.Command("systemctl", "is-system-running").Output()
	if strings.TrimSpace(string(out)) == "stopping" {
		return true
	}
	out, _ = exec.Command("busctl", append([]string{"get-property"}, append(strings.Fields(logindManager), "PreparingForShutdown")...)...).Output()
	return strings.TrimSpace(string(out)) == "b true"
}

// rebootFix is the fix of what waits for a reboot: --reboot on ref, the server as an address
// names it, its placeholder with none known.
func rebootFix(ref string) report.Remedy {
	return report.Offer(report.Fix, "reboot the server at a quiet time (its containers with a restart policy come back once Docker starts):", remote.ServerCommand(ref, "--reboot"))
}

// rebootFlag is the system's restart flag under root (remote.RebootRequired, "" the host's):
// whether it is up, and the packages it names, once each.
func rebootFlag(root string) (bool, []string) {
	if _, err := os.Stat(root + remote.RebootRequired); err != nil {
		return false, nil
	}
	var pkgs []string
	if data, err := os.ReadFile(root + remote.RebootRequired + ".pkgs"); err == nil {
		for _, p := range strings.Fields(string(data)) {
			if !slices.Contains(pkgs, p) {
				pkgs = append(pkgs, p)
			}
		}
	}
	return true, pkgs
}
