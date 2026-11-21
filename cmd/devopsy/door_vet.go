package main

import (
	"bytes"
	"cmp"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// A vet is the admin's program for the labels under a prefix (door: vets:), run by the door on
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
// vet's words above; vetForAdmin one of the admin's, the vet's words above too. Any other, a
// kill at the bound and a vet that did not start are the admin's.
const (
	vetRefused  = 1
	vetForAdmin = 2
)

// vetBump is a vet's `bump <project> <n>` line: make project's counter greater than n
// (generations.bump).
type vetBump struct {
	project string
	n       uint64
}

// vetRun is what one run of a vet gave: its exit status (status, -1 for a signal's end), or
// killed at its bound, or startErr when it did not start; broken says why its stdout is no
// vet's (past vetMaxOut, a part of a line, a line of no form), else its problems line
// (problems, -1 for none); bumps are its bump lines, broken or not; said is what it said on
// stderr.
type vetRun struct {
	status   int
	killed   bool
	startErr error
	broken   string
	bumps    []vetBump
	problems int
	said     string
}

// vetWhat is how the door names a vet in what it says: the project's labels under its prefix,
// with no word of the vet's own.
func vetWhat(prefix string) string {
	return "this server's check of the project's " + prefix + "* labels"
}

// vet runs v on checked, the file compose is to run, and says its verdict: 0 when it allows,
// else the door's exit, doorForNow for what is of the moment, everything said (vetVerdict). The user is asked for again before each
// run (stillAsked): a vet writes on the user's behalf. Its bump lines are honoured after every
// run, whatever its exit (generations.bump), and a run that refused for the project after a
// bump of a live project's runs once more, under its own bound, its verdict the rerun's alone:
// what the vet waited on may have ended long before the bump. A bump in the rerun is done, and
// nothing runs again: a last run that refused after a bump with no problems line is of the
// moment (vetVerdict).
func (s *doorSide) vet(v remote.DoorVet, checked []byte) int {
	for again := false; ; again = true {
		if err := s.stillAsked(); err != nil {
			return doorRefusedOn(s.logger(), doorRefusal(s.handedOver), fmt.Errorf("refused: %w", err))
		}
		run := s.runVet(v, checked)
		bumped, err := s.gens.bump(run.bumps)
		if err != nil {
			doorRefusedOn(s.logger(), doorRefusal(s.handedOver), fmt.Errorf("refused: %w: try again", err))
			return doorForNow
		}
		if !bumped || again || run.status != vetRefused || run.broken != "" {
			return s.vetVerdict(v, run)
		}
	}
}

// runVet runs v once on checked, in a process group of its own, under a claim's guard
// (claimCut), so a signal to the door kills it whole, and bounded (vetWait, the side's own when
// set), its wait said past vetQuiet; its stdout read up to vetMaxOut (parseVetOut), its stderr
// passed on as it comes.
func (s *doorSide) runVet(v remote.DoorVet, checked []byte) vetRun {
	var said bytes.Buffer
	out := capBuffer{max: vetMaxOut}
	c := exec.Command(v.Command)
	c.Stdin, c.Stdout, c.Stderr = bytes.NewReader(checked), &out, io.MultiWriter(os.Stderr, &said)
	c.Env = append(slices.Clone(s.env), "DEVOPSY_DOOR_PROJECT="+s.policy.Project, "DEVOPSY_DOOR_JOINABLE="+strings.Join(s.policy.Joinable, ","), "DEVOPSY_DOOR_USERS="+s.liveUsers)
	if s.projectID != "" {
		c.Env = append(c.Env, "DEVOPSY_DOOR_PROJECT_ID="+s.projectID)
	}
	if s.gens.doorDir != "" {
		c.Env = append(c.Env, "DEVOPSY_DOOR_GENERATIONS="+s.gens.dir())
	}
	g := s.claimCut()
	defer g.end()
	w := boundedWait{what: vetWhat(v.Prefix), bound: cmp.Or(s.vetWait, vetWait), quiet: vetQuiet}
	killed, err := g.runSaid(c, w, s.logger())
	run := vetRun{status: -1, killed: killed, said: strings.TrimSpace(said.String())}
	run.bumps, run.problems, run.broken = parseVetOut(out.Bytes(), out.over)
	switch {
	case killed:
	case c.ProcessState == nil:
		run.startErr = err
	default:
		run.status = c.ProcessState.ExitCode()
	}
	return run
}

// vetVerdict says what run gave and is the door's exit for it, 0 when it allows: a refusal of
// the project's ends with the door's own line (vetRefusal), 2, one after a bump with no
// problems line, which a rerun was to say, is of the moment (vetForNow), and what is the
// admin's is said
// for the admin, by its code (report.VetFailed, report.VetTimedOut), the vet's words above it,
// doorForNow: the project has nothing to change for it. The refusals' log keeps the verdict
// and the vet's words.
func (s *doorSide) vetVerdict(v remote.DoorVet, run vetRun) int {
	log := s.logger()
	switch {
	case run.startErr != nil:
		log.SayForAdmin(report.ErrorLevel, report.VetFailed)
		doorRecord(fmt.Sprintf("refused: the vet %s did not start: %v", v.Command, run.startErr))
	case run.killed:
		log.SayForAdmin(report.ErrorLevel, report.VetTimedOut)
		doorRecord(fmt.Sprintf("refused: the vet %s did not end in %s: %s", v.Command, boundWords(cmp.Or(s.vetWait, vetWait)), run.said))
	case run.broken != "":
		log.SayForAdmin(report.ErrorLevel, report.VetFailed)
		doorRecord(fmt.Sprintf("refused: the vet %s is broken, %s: %s", v.Command, run.broken, run.said))
	case run.status == 0:
		return 0
	case run.status == vetRefused && run.problems < 0 && len(run.bumps) > 0:
		// A refusal after a bump with no problems line leaves its words to the rerun, which
		// either did not run (no bump of a live project's) or bumped again.
		line := vetForNow(v.Prefix, s.judging)
		log.Error(line)
		doorRecord(line + ": " + run.said)
	case run.status == vetRefused:
		line := vetRefusal(v.Prefix, run.problems, s.judging)
		log.Error(line)
		doorRecord(line + ": " + run.said)
		return 2
	default:
		log.SayForAdmin(report.ErrorLevel, report.VetFailed)
		doorRecord(fmt.Sprintf("refused: the vet %s exited %d: %s", v.Command, run.status, run.said))
	}
	return doorForNow
}

// vetRefusal is the door's line after a refusal of the project's: built from the vet's prefix,
// its count of problems when it printed one (problems, -1 for none), pointing up to the vet's
// own words, and ending in what came of it: nothing started, or at a judge (judging), before
// anything was to start, that nothing would.
func vetRefusal(prefix string, problems int, judging bool) string {
	end := vetEnd(judging)
	if problems < 0 {
		return "refused by " + vetWhat(prefix) + ", for what it says above" + end
	}
	return "refused by " + vetWhat(prefix) + ": " + plural(problems, "problem") + ", above" + end
}

// vetForNow is the door's line for a refusal of the moment by the vet of prefix: one that
// asked a bump and left what it found to its rerun, which did not settle it.
func vetForNow(prefix string, judging bool) string {
	return "refused for now by " + vetWhat(prefix) + vetEnd(judging) + ": try again"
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
// lines only, each `bump <project> <n>` (a project's name, a decimal number) or a single
// `problems <n>`. Anything else makes the vet broken, said in broken; the bump lines of its
// well-formed lines are given all the same, the vet having written what they follow.
func parseVetOut(out []byte, over bool) (bumps []vetBump, problems int, broken string) {
	problems = -1
	if over {
		return nil, -1, fmt.Sprintf("its output is past %d bytes", vetMaxOut)
	}
	text := string(out)
	if text != "" && !strings.HasSuffix(text, "\n") {
		broken = "its output ends in a part of a line"
		text = text[:strings.LastIndex(text, "\n")+1]
	}
	for _, line := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
		if line == "" && text == "" {
			break
		}
		f := strings.Split(line, " ")
		switch {
		case len(f) == 3 && f[0] == "bump" && remote.ValidName(f[1]):
			if n, ok := parseDecimal(f[2]); ok {
				bumps = append(bumps, vetBump{project: f[1], n: n})
				continue
			}
		case len(f) == 2 && f[0] == "problems" && problems < 0:
			if n, ok := parseDecimal(f[1]); ok {
				problems = int(n)
				continue
			}
		}
		if broken == "" {
			broken = "its output holds a line that is no bump or problems line: " + strconv.Quote(line)
		}
	}
	return bumps, problems, broken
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

// logger is what the side says through: its own log, else report's default.
func (s *doorSide) logger() *report.Logger { return cmp.Or(s.log, report.Default()) }
