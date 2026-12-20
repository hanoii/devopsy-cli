package main

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// A vet is the admin's program for the labels its label matches (door: vets:), run by the door on
// a file that starts containers and carries such labels, the file on stdin. What it may print
// and how it exits is an interface between devopsy and the program (internals/door.md,
// docs/project-users.md).

// vetWait bounds a vet's run, past which its process group is killed and the start refused as
// the admin's.
const vetWait = 2 * time.Minute

// vetQuiet is how long a vet runs before the door says it waits for it: most end well before.
const vetQuiet = 2 * time.Second

// vetMaxOut is how much of a vet's stdout the door reads: a vet that prints more is broken.
const vetMaxOut = 64 << 10

// A vet's exit statuses past 0, which allows: vetRefused is a refusal of the project's, the
// vet's words above; vetForAdmin one of the admin's, the vet's words above too; vetRefusedNow
// a refusal for now, which the same start may pass later, the vet's words above saying why.
// Any other, a kill at the bound and a vet that did not start are the admin's.
const (
	vetRefused    = 1
	vetForAdmin   = 2
	vetRefusedNow = 3
)

// vetBump is a vet's `bump <project> <n>` line: make project's counter greater than n
// (generations.bump).
type vetBump struct {
	project string
	n       uint64
}

// vetRun is what one run of a vet gave: its exit status (status, -1 for a signal's end), or
// killed at its bound, or startErr when it did not start; what its stdout said (vetOut); said
// is what it said on stderr, trimmed, for the record, and words the same as it came, said with
// its verdict (vetVerdict), never as it comes.
type vetRun struct {
	vetOut
	status int
	killed bool
	// short says the run was bounded by what was left of a judge's shared bound, less than
	// its own: a kill then is the request's time spent, not the vet's.
	short    bool
	bound    time.Duration
	startErr error
	said     string
	words    vetWords
}

// vetWords are a vet's held words (its stderr, vetRun.words): text, its first vetMaxOut bytes,
// and cut, whether it wrote more, which is said after them (sayVetWords).
type vetWords struct {
	text string
	cut  bool
}

// and is w with then's words after them, a first run's before its rerun's.
func (w vetWords) and(then vetWords) vetWords {
	return vetWords{w.text + then.text, w.cut || then.cut}
}

// vetOut is what a vet's stdout said: broken says why it is no vet's (past vetMaxOut, a part
// of a line, a line of no form), else its problems line (problems, -1 for none) and whether it
// asked to be run again (again); bumps are its bump lines, broken or not.
type vetOut struct {
	broken   string
	bumps    []vetBump
	problems int
	again    bool
}

// vetWhat is how the door names a vet in what it says: the project's labels its label matches,
// a namespace's or one key's, with no word of the vet's own.
func vetWhat(label string) string {
	if _, ns := door.LabelNamespace(label); ns {
		return "this server's check of the project's " + label + " labels"
	}
	return "this server's check of the project's " + label + " label"
}

// vet runs v on checked, the file compose is to run, and says its verdict: 0 when it allows,
// else the door's exit by the verdict's kind (doorSide.exit), everything said (vetVerdict).
// The user is asked for again before each run (stillAsked): a vet writes on the user's behalf.
// Its bump lines are honoured after every run, whatever its exit (generations.bump), and a run
// that asked to be run again (its again line) runs once more after them, under its own bound,
// its verdict the rerun's alone, told it is one (runVet): what the vet waited on may have ended
// long before the bump. An again in the rerun runs nothing more, so the rerun says its refusal
// itself, nor one of a broken vet's or one killed at its bound, whose whole wait the bound is.
func (s *doorSide) vet(v remote.DoorVet, checked []byte) int {
	var words vetWords
	for rerun := false; ; rerun = true {
		if err := s.stillAsked(); err != nil {
			return doorRefusedOn(s.logger(), s.exitOf(err), vetSaid{fmt.Errorf("refused: %w", err), words})
		}
		run := s.runVet(v, checked, rerun)
		// A first run's words are said with the rerun's verdict, before the rerun's own, and kept
		// with them.
		run.words = words.and(run.words)
		words = run.words
		run.said = strings.TrimSpace(run.words.text)
		if err := s.gens.bump(run.bumps); err != nil {
			return s.startFailed(vetSaid{err, run.words})
		}
		if rerun || !run.again || run.broken != "" || run.killed {
			return s.vetVerdict(v, run)
		}
	}
}

// runVet runs v once on checked, in a process group of its own, under a claim's guard
// (claimCut), so a signal to the door kills it whole, and bounded (vetWait, the side's own when
// set), its wait said past vetQuiet; its stdout read up to vetMaxOut (parseVetOut), its stderr
// kept to be said with its verdict (vetRun.words): passed on as it came, the vet's words would
// reach the caller's pipe before a refusal is recorded, which a caller that closes or fills
// that pipe would then keep from being recorded. A rerun (rerun) has DEVOPSY_DOOR_RERUN=1, the first run none, so a vet
// whose again would be ignored says its refusal instead.
func (s *doorSide) runVet(v remote.DoorVet, checked []byte, rerun bool) vetRun {
	said := headBuffer{max: vetMaxOut}
	out := capBuffer{max: vetMaxOut}
	c := exec.Command(v.Command)
	c.Stdin, c.Stdout, c.Stderr = bytes.NewReader(checked), &out, &said
	c.Env = append(slices.Clone(s.env), "DEVOPSY_DOOR_PROJECT="+s.policy.Project, "DEVOPSY_DOOR_JOINABLE="+strings.Join(s.policy.Joinable, ","), "DEVOPSY_DOOR_USERS="+s.liveUsers)
	if s.projectID != "" {
		c.Env = append(c.Env, "DEVOPSY_DOOR_PROJECT_ID="+s.projectID)
	}
	if s.gens.doorDir != "" {
		c.Env = append(c.Env, "DEVOPSY_DOOR_GENERATIONS="+s.gens.dir())
	}
	if rerun {
		c.Env = append(c.Env, "DEVOPSY_DOOR_RERUN=1")
	}
	// A process the vet left outside its group (a session of its own) that keeps its stdout or
	// stderr open ends Wait a second after the vet, its exit then read from ProcessState
	// (exec.ErrWaitDelay for one that succeeded): the group's end never reaches it, and the door
	// would wait as long as it lives, past the bound, holding the start locks and the generation.
	c.WaitDelay = time.Second
	g := s.claimCut()
	defer g.end()
	cut := s.bound.cut(vetWhat(v.Label), cmp.Or(s.vetWait, vetWait))
	w := boundedWait{what: cut.what, bound: cut.bound, quiet: vetQuiet}
	killed, err := g.runSaid(c, w, s.logger())
	run := vetRun{status: -1, killed: killed, short: cut.short, bound: w.bound, said: strings.TrimSpace(said.String()), words: vetWords{said.String(), said.cut}}
	run.vetOut = parseVetOut(out.Bytes(), out.over)
	switch {
	case killed:
	case c.ProcessState == nil:
		run.startErr = err
	default:
		run.status = c.ProcessState.ExitCode()
	}
	return run
}

// vetVerdict says what run gave and is the door's exit for it (doorSide.exit), 0 when it
// allows: a refusal of the project's ends with the door's own line (vetRefusal), refusedToFix;
// one for now with the door's line saying to try again (vetForNow), refusedForNow; a run cut
// short by the request's shared bound, of the moment too, waitRanOut; and what is the admin's is
// said for the admin, by its code (report.VetFailed, report.VetTimedOut), the vet's words above
// it, couldNotTell: the project has nothing to change for it, and only the admin can. The
// refusals' log keeps the verdict and the vet's words, recorded before anything is said; the
// vet's words are said with the verdict, an allow's too.
func (s *doorSide) vetVerdict(v remote.DoorVet, run vetRun) int {
	log := s.logger()
	// The vet's words, said with the verdict, after its record (doorRefuse), as bytes of the
	// vet's own on the door's output (heldOut).
	with := func(say func()) func() {
		return func() {
			sayVetWords(log, run.words)
			say()
		}
	}
	switch {
	case run.startErr != nil:
		doorRefuse(refusalLine{kind: couldNotTell, vet: true, code: report.VetFailed.ID}, "refused: the vet "+v.Command+" did not start: "+report.OneLine(run.startErr), with(func() { log.SayForAdmin(report.ErrorLevel, report.VetFailed) }))
	case run.killed && run.short:
		// The request's time ran out, spent mostly on the waits before the vet: its own two
		// minutes never came, so no W0012, and the next try waits less.
		line := vetCutShort(v.Label, s.judging)
		doorRefuse(refusalLine{kind: waitRanOut, vet: true}, fmt.Sprintf("%s: the vet %s had %s left: %s", line, v.Command, boundWords(run.bound), run.said), with(func() { log.Error(line) }))
		return s.exit(waitRanOut)
	case run.killed:
		doorRefuse(refusalLine{kind: couldNotTell, vet: true, code: report.VetTimedOut.ID}, fmt.Sprintf("refused: the vet %s did not end in %s: %s", v.Command, boundWords(cmp.Or(s.vetWait, vetWait)), run.said), with(func() { log.SayForAdmin(report.ErrorLevel, report.VetTimedOut) }))
	case run.broken != "":
		doorRefuse(refusalLine{kind: couldNotTell, vet: true, code: report.VetFailed.ID}, fmt.Sprintf("refused: the vet %s is broken, %s: %s", v.Command, run.broken, run.said), with(func() { log.SayForAdmin(report.ErrorLevel, report.VetFailed) }))
	case run.status == 0:
		with(func() {})()
		return 0
	case run.status == vetRefusedNow:
		line := vetForNow(v.Label, s.judging)
		doorRefuse(refusalLine{kind: refusedForNow, vet: true}, line+": "+run.said, with(func() { log.Error(line) }))
		return s.exit(refusedForNow)
	case run.status == vetRefused:
		line := vetRefusal(v.Label, run.problems, s.judging)
		doorRefuse(refusalLine{kind: refusedToFix, vet: true}, line+": "+run.said, with(func() { log.Error(line) }))
		return s.exit(refusedToFix)
	default:
		doorRefuse(refusalLine{kind: couldNotTell, vet: true, code: report.VetFailed.ID}, fmt.Sprintf("refused: the vet %s exited %d: %s", v.Command, run.status, run.said), with(func() { log.SayForAdmin(report.ErrorLevel, report.VetFailed) }))
	}
	return s.exit(couldNotTell)
}

// vetRefusal is the door's line after a refusal of the project's: built from the vet's label,
// its count of problems when it printed one (problems, -1 for none), pointing up to the vet's
// own words, and ending in what came of it: nothing started, or at a judge (judging), before
// anything was to start, that nothing would.
func vetRefusal(label string, problems int, judging bool) string {
	end := vetEnd(judging)
	if problems < 0 {
		return "refused by " + vetWhat(label) + ", for what it says above" + end
	}
	return "refused by " + vetWhat(label) + ": " + plural(problems, "problem") + ", above" + end
}

// vetForNow is the door's line for a refusal for now by the vet of label (vetRefusedNow), its
// own words above saying why.
func vetForNow(label string, judging bool) string {
	return "refused for now by " + vetWhat(label) + vetEnd(judging) + ": try again"
}

// vetCutShort is the door's line for a vet ended when a judge's time ran out, spent on what
// it waited for before (doorSide.bound): of the moment, the next try having its whole time.
func vetCutShort(label string, judging bool) string {
	return waitLine(vetWhat(label) + " had too little of this check's time left, spent waiting for other work on the server" + vetEnd(judging))
}

// vetEnd is how the door's line after a vet's refusal ends: nothing started, or at a judge
// (judging), before anything was to start, that nothing would.
func vetEnd(judging bool) string {
	if judging {
		return ", so nothing would start"
	}
	return ", so nothing started"
}

// parseVetOut reads a vet's stdout, out, over when it printed past what was kept of it: whole
// lines only, each `bump <project> <n>` (a project's name, a decimal number), `again`, or a
// single `problems <n>`. Anything else makes the vet broken, said in broken; the bump lines of
// its well-formed lines are given all the same, the vet having written what they follow.
func parseVetOut(out []byte, over bool) vetOut {
	o := vetOut{problems: -1}
	if over {
		o.broken = fmt.Sprintf("its output is past %d bytes", vetMaxOut)
		return o
	}
	text := string(out)
	if text != "" && !strings.HasSuffix(text, "\n") {
		o.broken = "its output ends in a part of a line"
		text = text[:strings.LastIndex(text, "\n")+1]
	}
	for _, line := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
		if line == "" && text == "" {
			break
		}
		f := strings.Split(line, " ")
		switch {
		case line == "again":
			o.again = true
			continue
		case len(f) == 3 && f[0] == "bump" && remote.ValidName(f[1]):
			// The counter the bump writes, past n, must read back: a number past what a
			// counter holds would leave one no read takes.
			if n, ok := parseDecimal(f[2]); ok && readsBack(n+1) {
				o.bumps = append(o.bumps, vetBump{project: f[1], n: n})
				continue
			}
		case len(f) == 2 && f[0] == "problems" && o.problems < 0:
			if n, ok := parseDecimal(f[1]); ok {
				o.problems = int(n)
				continue
			}
		}
		if o.broken == "" {
			o.broken = "its output holds a line that is no bump, problems or again line: " + strconv.Quote(line)
		}
	}
	return o
}

// parseDecimal reads s as a decimal number as devopsy writes one: digits only, no leading zero
// but 0 itself, at most 18 of them, so one more still fits.
func parseDecimal(s string) (uint64, bool) {
	if s == "" || len(s) > 18 || len(s) > 1 && s[0] == '0' || strings.Trim(s, "0123456789") != "" {
		return 0, false
	}
	n, err := strconv.ParseUint(s, 10, 64)
	return n, err == nil
}

// readsBack says whether n, written as devopsy writes a number, reads back (parseDecimal).
func readsBack(n uint64) bool {
	_, ok := parseDecimal(strconv.FormatUint(n, 10))
	return ok
}

// logger is what the side says through: its own log, else report's default.
func (s *doorSide) logger() *report.Logger { return cmp.Or(s.log, report.Default()) }

// vetSaid is the error a start ends with where its vet ran and something other than its verdict
// refused it (its user no longer asked for before a rerun, a bump that failed): words, the vet's
// held words (vetRun.words), said above the refusal and kept in its record, wherever it is said
// (doorRefusedSaying, startFailed, through withVetWords), as a verdict's are (vetVerdict).
type vetSaid struct {
	error
	words vetWords
}

func (v vetSaid) Unwrap() error { return v.error }

// withVetWords is what, a refusal's record, with the vet's words err carries (vetSaid) kept
// after it, a cut said, and those words, none for none, to be said (sayVetWords).
func withVetWords(what string, err error) (string, vetWords) {
	var v vetSaid
	if !errors.As(err, &v) || v.words.text == "" {
		return what, vetWords{}
	}
	said := ": the vet said: "
	if v.words.cut {
		said = ": the vet said, its words " + vetCutWords + ": "
	}
	return what + said + strings.TrimSpace(v.words.text), v.words
}

// sayVetWords says w, a vet's held words, on l's writer as the vet said them, a last line with
// no newline ended so the door's next line starts a line of its own, then the door's line saying
// they were cut where they were: the one way a vet's words reach its caller.
func sayVetWords(l *report.Logger, w vetWords) {
	if w.text == "" {
		return
	}
	words := w.text
	if !strings.HasSuffix(words, "\n") {
		words += "\n"
	}
	_, _ = io.WriteString(l.Writer(), words)
	if w.cut {
		l.Info("the vet's words " + strings.Replace(vetCutWords, " left out", " were left out", 1))
	}
}

// vetCutWords say a vet's words were cut at vetMaxOut.
var vetCutWords = fmt.Sprintf("past the first %d KiB left out", vetMaxOut>>10)

// headBuffer keeps the first max bytes written to it and takes the rest without keeping it: a
// vet's stderr, held to be said (vetRun.words), never past what the door reads of its stdout.
type headBuffer struct {
	buf bytes.Buffer
	max int
	// cut says more was written than it kept.
	cut bool
}

func (b *headBuffer) Write(p []byte) (int, error) {
	room := max(b.max-b.buf.Len(), 0)
	b.buf.Write(p[:min(len(p), room)])
	b.cut = b.cut || len(p) > room
	return len(p), nil
}

func (b *headBuffer) String() string { return b.buf.String() }
