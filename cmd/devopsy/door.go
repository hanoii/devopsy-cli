package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// The deploy user's side of the door, from sudo: it checks a project user's request
// and runs it, and never reads the project's tree itself, what it needs of that coming
// from runDoorRead, run as the project user. So no link or swap there can show it
// anything of the deploy user's. The project user's side is door_client.go.

// doorEnvironment leaves only what this user is, whatever sudo was set to keep: a
// caller's PATH would choose the docker this runs, and its HOME the config it obeys. What the
// caller's session carries for its hints (the door's sudo keeps it, remote.SessionFrom
// checks it) is read first and returned, so nothing the door starts sees it.
func doorEnvironment() (home string, asked remote.Session, err error) {
	asked = remote.SessionFrom(os.Getenv)
	u, err := currentUser()
	if err != nil {
		return "", remote.Session{}, err
	}
	os.Clearenv()
	os.Setenv("PATH", "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin")
	os.Setenv("HOME", u.HomeDir)
	return u.HomeDir, asked, nil
}

// doorAsOwner refuses a door whose real (uid) or effective (euid) uid is not the deploy user's
// on h, the one the door's client asks sudo for (deployUserOf: the server's record, else who
// owns self, the binary), whose config and space the door obeys. sudo's rule runs it as that user
// (-u), and a sudo that reads the rule's group as enough alone (sudo-rs, for
// `sudo -g devopsy-door`) runs it as its caller, under the door's group, on a config and a
// HOME of the caller's.
// The refusal offers the request asked again as the rule says, args its words.
func doorAsOwner(h setupHost, self string, uid, euid int, args []string) error {
	name, err := deployUserOf(h, self)
	if err != nil {
		return fmt.Errorf("refused: the door runs as the deploy user, which is not known: %w", err)
	}
	deploy := lookupLogin(h, name, 0)
	if deploy == nil {
		return fmt.Errorf("refused: the door runs as the deploy user, %s, whom this server does not know", name)
	}
	if want := strconv.Itoa(uid); deploy.Uid == want && strconv.Itoa(euid) == want {
		return nil
	}
	words := []string{"sudo", "-u", deploy.Username, "-g", remote.DoorRunGroup, remote.QuoteWord(self), doorFlag}
	for _, a := range args {
		words = append(words, remote.QuoteWord(a))
	}
	return &report.Failure{Msg: fmt.Sprintf("refused: the door runs as %s, the deploy user, never as uid %d", deploy.Username, uid),
		Remedies: []report.Remedy{report.Fix("ask it as its sudo rule says:", strings.Join(words, " "))}}
}

// doorGroupHeld refuses a door not running under remote.DoorRunGroup, its effective group, by
// which the firewall covers what it starts on the host: sudo's rule gives it that group (-g),
// and a door asked without it would start registry clients nothing holds.
func doorGroupHeld() error {
	g, err := user.LookupGroup(remote.DoorRunGroup)
	if err != nil {
		return fmt.Errorf("refused: no group %s here: --project-users add makes it", remote.DoorRunGroup)
	}
	if strconv.Itoa(os.Getegid()) != g.Gid {
		return fmt.Errorf("refused: the door runs under the group %s (sudo -g %s), which the firewall covers", remote.DoorRunGroup, remote.DoorRunGroup)
	}
	return nil
}

// doorServes says why the server's door can serve none of its users, nil when it can or it has
// none: the one judgment of everything the door reads of the server before a request, not of
// its caller (its settings and its users' entries, a space, the server's proxy, the release
// settings, the release root), for the door's refusal (refuseSettings) and the admin's --project-users and
// --server-info alike (sayDoorUnread, ServerInfo.DoorUnread), which then say the same.
func doorServes() error {
	d, err := remote.ServerDoor()
	if err != nil {
		return err
	}
	if d == nil || len(d.Users) == 0 {
		return nil
	}
	// Judged here, not with the config: the deploy user's own reads of it (its releases, the
	// setup that names the space) go on without one, and only the door has nothing without.
	if d.Space == "" {
		return errors.New("door: no space:, the project users' directory, which --project-users setup writes")
	}
	// The ids the live users' list is written from at every request's start.
	for _, u := range d.Users {
		if _, _, err := readProjectID(door.ProjectIDFileOf(remote.DoorDir(), u.Project)); err != nil {
			return err
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	if _, err := serverProxy(home); err != nil {
		return err
	}
	r, err := remote.ReleaseSettings()
	if err != nil {
		return err
	}
	_, err = serverProjects(nil, r.Root)
	return err
}

// sayDoorUnread says, to the deploy user, that the door's settings do not read (err, ServerDoor's),
// by the code a project user is refused with (report.DoorConfigUnread), the error its detail.
func sayDoorUnread(l *report.Logger, lv report.Level, err error) {
	if l.Shows(lv) {
		l.SayCode(lv, report.DoorConfigUnread, []string{l.Words(err)})
	}
}

// doorNotHere is the door's exit when it has nothing to say of this user: 1, as sudo's own when
// it has no rule for a user, which an ask takes for a server with no door (doorRefusedIt).
const doorNotHere = 1

// refuseSettings says, through l, why the door has no settings for who (err, from reading them
// before any request: DoorSettingsOf, doorPolicy, the release settings): a user its door does not
// have is not the door saying no, doorNotHere, which a question whose failure has a plain way
// on takes as such (doorRefusedIt); any other is the admin's, said by its code
// (report.DoorConfigUnread) and nothing of the config, its path and its words the deploy
// user's, who reads them in its own --project-users or --server-info (sayDoorUnread). code is the
// request's refusal (doorRefusal).
func refuseSettings(l *report.Logger, who string, code int, err error) int {
	if errors.Is(err, remote.ErrNotADoorUser) {
		l.Error(fmt.Sprintf("refused: %s is not a project user here", who))
		return doorNotHere
	}
	l.SayForAdmin(report.ErrorLevel, report.DoorConfigUnread)
	return code
}

// A judge's exits past 0 and doorAskRefused, one per kind of its refusal (doorExit), which its
// caller tells apart (judgeExit): doorForNow for a refusal of the moment, which the same request
// may pass later (a vet's refusal for now, forNow); doorWaitRanOut for a wait of its side that
// ran out (waitEnded: the live users' list, the start locks, the generations, a claim's locks, a
// vet cut short by the request's bound); doorCouldNotTell for what kept it from telling (the
// door's own setup, the admin's settings or vet, a read, Docker), said by the door. Between
// devopsy's pieces only; any other request refuses every kind alike (doorRefusal).
const (
	doorCouldNotTell = 3
	doorForNow       = 4
	doorWaitRanOut   = 5
)

// doorKind is what a refusal of the door is, decided where its error is made, by the marks every
// check uses (doorKindOf), and told to a judge's caller by its exit (doorExit).
type doorKind int

const (
	// refusedToFix: what the door checks is wrong (report.Refusal, or internal/door's own
	// door.Refusal), for the project to fix.
	refusedToFix doorKind = iota
	// refusedForNow: wrong for the moment only (forNow, a vet's refusal for now).
	refusedForNow
	// waitRanOut: a wait that ran out (waitEnded).
	waitRanOut
	// couldNotTell: what kept the door from telling, any error unmarked.
	couldNotTell
)

// doorKindOf is the kind of err, a refusal of the door's, by its marks: an error none marks is
// one that kept the door from telling, so a mark forgotten reads as that, the checks' default.
func doorKindOf(err error) doorKind {
	switch {
	case errors.As(err, new(waitEnded)):
		return waitRanOut
	case errors.As(err, new(forNow)):
		return refusedForNow
	case errors.As(err, new(*report.Refusal)), errors.As(err, new(*door.Refusal)):
		return refusedToFix
	}
	return couldNotTell
}

// kindOfExit is the kind code is the door's exit for (kindExits), ok unset for none of them.
func kindOfExit(code int) (k doorKind, ok bool) {
	for kind, c := range kindExits {
		if c == code {
			return doorKind(kind), true
		}
	}
	return 0, false
}

// forNow marks an error as a refusal of the moment, which the same request passes when asked
// again (the user's keys changed during it): a judge's doorForNow.
type forNow struct{ error }

func (f forNow) Unwrap() error { return f.error }

// doorExit is the door's exit for a refusal of kind k: an ask's that answers by kind (byKind,
// answersByKind) one per kind, doorAskRefused, doorForNow, doorWaitRanOut or doorCouldNotTell
// (kindExits), so the restart after a failed release tells "try again" from a fix by it and
// the activity a refusal from a wait or a failure; any other request's doorRefusal, whatever
// the kind.
func doorExit(byKind, handedOver bool, k doorKind) int {
	if !byKind {
		return doorRefusal(handedOver)
	}
	return kindExits[k]
}

// kindExits is the exit of each kind for an ask that answers by kind (doorExit).
var kindExits = [...]int{refusedToFix: doorAskRefused, refusedForNow: doorForNow, waitRanOut: doorWaitRanOut, couldNotTell: doorCouldNotTell}

// isJudge says whether args, the door's request, is a judge.
func isJudge(args []string) bool { return len(args) > 0 && args[0] == "judge" }

// answersByKind says whether args, the door's request, answers by the kind of its refusal
// (doorExit): a judge, and the uids every load of a release asks for, whose caller may be a
// check run before anything changes, which exits busy for a wait (lockGaveUp).
func answersByKind(args []string) bool {
	return isJudge(args) || len(args) > 0 && args[0] == "uids"
}

// doorUntold is the exit of a request args the door refuses before it reads the request (its own
// setup, its settings, the space, the firewall, the claims), which kept it from telling.
func doorUntold(args []string) int {
	return doorExit(answersByKind(args), handedOver(args), couldNotTell)
}

// exit is s's doorExit for k, by its request.
func (s *doorSide) exit(k doorKind) int { return doorExit(s.byKind, s.handedOver, k) }

// exitOf is s's exit for err, by its kind (doorKindOf).
func (s *doorSide) exitOf(err error) int { return s.exit(doorKindOf(err)) }

// doorLog, once the server's space is known, keeps what was refused and who asked:
// what a leaked key tried is worth having, and a real release asks for nothing refused.
var doorLog string

// doorAskRefused is the door's exit when it refuses an ask (doorAnswered), which the devopsy asking
// tells from sudo's own failure, 1 (doorRefusedIt). A request handed over (handedOver) is
// refused with 1, a failure as any command's, since its exit is the project user's command's.
const doorAskRefused = 2

// handedOver says whether the request args is one a project user's devopsy hands over to the
// door, sudo run in its place (doorHandOver): its exit is the project user's command's.
func handedOver(args []string) bool {
	return len(args) > 0 && slices.Contains([]string{"compose", "down", "request"}, args[0])
}

// doorRefusal is the door's exit for a refusal: 1 for a request handed over, doorAskRefused
// for an ask.
func doorRefusal(handedOver bool) int {
	if handedOver {
		return 1
	}
	return doorAskRefused
}

// doorRefused says and records the door's refusal err, and is its exit, code.
func doorRefused(code int, err error) int { return doorRefusedOn(report.Default(), code, err) }

// doorRefusedOn is doorRefused, said through l: a wait that ran out (doorKindOf) in the one
// line for it (waitLine), by the wait's own words alone (waitEnded, each wait's what), since the
// error around them may name the deploy user's paths; any other refusal whole.
func doorRefusedOn(l *report.Logger, code int, err error) int {
	return doorRefusedSaying(l, code, err, "")
}

// doorRefusedSaying is doorRefusedOn, adminCode the id of a code said for the admin with the
// refusal (its door-refused line's code), "" for none.
func doorRefusedSaying(l *report.Logger, code int, err error, adminCode string) int {
	// What the door could not keep (a line the log did not take, its run unrecorded): the
	// admin's to fix, said with its code.
	var u unkept
	isUnkept := errors.As(err, &u)
	unwritten := isUnkept && adminCode == ""
	if unwritten {
		adminCode = u.code.ID
	}
	what, words := withVetWords(err.Error(), err)
	// A Failure under a mark of its kind (report.Refused) keeps its details in the log too.
	if f := (*report.Failure)(nil); errors.As(err, &f) {
		details := f.Details
		if c := f.Cause(); c != nil {
			details = append(details[:len(details):len(details)], report.OneLine(c))
		}
		if len(details) > 0 {
			what += ": " + strings.Join(details, "; ")
		}
	}
	// A wait for the project's turn that ran out writes no line, which would wait for it again.
	// What the door could not keep is refused for now in its line, and exits as a wait (exitOf).
	kind := doorKindOf(err)
	if isUnkept {
		kind = refusedForNow
	}
	doorRefuse(refusalLine{kind: kind, code: adminCode, none: errors.As(err, new(turnRanOut))}, what, func() {
		sayVetWords(l, words)
		switch {
		case isUnkept:
			// The admin's to fix, said with its code: trying again changes nothing until then.
			l.Error(unkeptLine(u.words))
		case doorKindOf(err) == waitRanOut:
			var ended waitEnded
			errors.As(err, &ended)
			l.Error(waitLine(string(ended)))
		default:
			l.Fail(err)
		}
		if unwritten {
			l.SayForAdmin(report.WarnLevel, u.code)
		}
	})
	return code
}

// refusals is a compose file's refusals (door.CheckFile) as one error, the check's refusal
// (report.Refused): one's own words, or "refused" once with each refusal its own detail, a
// refusal to fix among waits that ran out a refusal.
func refusals(refused []error) error {
	if len(refused) == 1 {
		return report.Refused(refused[0])
	}
	// Each a read the request's time ended (every bind's and build's past the first that ran
	// out): the check's time ran out at the first, said as it is, a wait.
	if !slices.ContainsFunc(refused, func(r error) bool { return doorKindOf(r) != waitRanOut }) {
		return refused[0]
	}
	f := &report.Failure{Msg: "refused: the server refuses what the compose file asks"}
	for _, r := range refused {
		f.Details = append(f.Details, strings.TrimPrefix(r.Error(), "refused: "))
	}
	return report.Refused(f)
}

// doorRefuse keeps a refusal (doorRecord, by r, what its words), then says it (say): a caller
// that closed the door's stderr ends the door at its first word, and one that leaves it full
// holds the door there until its end, so a refusal said first would go unrecorded.
func doorRefuse(r refusalLine, what string, say func()) {
	doorRecord(r, what)
	say()
}

// refused is s's doorRefused, with its request's code for err's kind (exitOf).
func (s *doorSide) refused(err error) int { return doorRefused(s.exitOf(err), err) }

// waitLine is the door's one line for a wait a request ended on, what (a waitEnded's words, a
// vet the request's time cut short): of the moment, so it says to try again, the next try
// having its whole time.
func waitLine(what string) string { return "refused for now: " + what + ": try again" }

// unkeptLine is the door's one line for what it could not keep of a request (unkept), what its
// words: the admin's to fix, so it says no "try again".
func unkeptLine(what string) string { return "refused: " + what }

// refusalLine is what a refusal's door-refused line says (doorRecord): its kind, whether a vet's
// verdict refused it, and the id of a code said for the admin with it.
type refusalLine struct {
	kind doorKind
	vet  bool
	code string
	// none: the refusal writes refused.log's line alone.
	none bool
}

// doorRecord keeps a refusal, what its words: a line of refused.log once the server's space is
// known, then from begin on (doorWriter) a door-refused line, by r, never by what.
func doorRecord(r refusalLine, what string) {
	if doorWriter != nil && !r.none {
		l := doorWriter.line(activity.KindDoorRefused)
		exit := kindExits[r.kind]
		l.Asked, l.Exit, l.Code = doorWriter.asked, &exit, r.code
		if r.vet {
			l.What = activity.DoorRefusedVet
		}
		defer doorWriter.note(l)
	}
	if doorLog == "" {
		return
	}
	if f, err := os.OpenFile(doorLog, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		// Its time first, UTC, so a refusal just seen stands out from older ones. Who is
		// sudo's word. The rest quoted, so a caller's cannot make a line of their own.
		fmt.Fprintf(f, "%s\t%s\t%q\t%q\n", time.Now().UTC().Format(time.RFC3339), doorWho, what, os.Args[1:])
		f.Close()
	}
}

var doorWho string

// doorAskedWord is what a request's door-refused line says was asked, args its
// words: the compose verb where it is one of door.Verbs, else the request's word where it is one
// of the door's (doorRequests), else none, never a word of the caller's own.
func doorAskedWord(args []string) string {
	if len(args) == 0 || !slices.Contains(doorRequests, args[0]) {
		return ""
	}
	if args[0] == "compose" && len(args) > 5 {
		if _, ok := door.Verbs[args[5]]; ok {
			return args[5]
		}
	}
	return args[0]
}

// doorRequests are the words a request of the door's starts with (doorSide.answer).
var doorRequests = []string{"entries", "mnt", "entry", "clone", "mark", "compose", "judge", "down", "request", "sync-key", "firewall", "uids", "free", "uid-claims"}

// inDoor is set by runDoor first thing: this devopsy serves a door's request, and writes no line
// of the activity log (activityLog).
var inDoor bool

// runDoor is the deploy user's side, from sudo: who asks comes from sudo and what
// they may from this server's config, and every word of theirs is hostile.
func runDoor(args []string) int {
	// Nothing of the door's side of a request writes the activity log (activityLog): what the
	// door serves is written as its own, never by its deploy user's lines.
	inDoor = true
	// A code the door says for the admin is a line of the activity log.
	report.Default().OnCode = doorCodeSaid
	// What the door says goes to its caller's pipe through a queue that never stops the door
	// (queuedOut), flushed within a bound before it exits or execs.
	queueDoorOut()
	defer flushDoorOut()
	// What the door says, held while it holds a lock another's request or the deploy user takes.
	report.SetDefault(report.Default().To(newHeldOut(report.Default().Writer(), report.Default().Color())))
	// Every refusal before the request is read kept the door from telling.
	refusal := doorUntold(args)
	// Before anything of the environment or a config is read: which user's config this is, is
	// whose process this is.
	if err := doorAsOwner(deployUserHost(), selfPath(), os.Getuid(), os.Geteuid(), args); err != nil {
		report.Fail(err)
		return refusal
	}
	// A caller's umask comes through sudo, and the door's modes are its own: none for its group
	// (doorDirMode), each mode another user needs set where it is made.
	syscall.Umask(0o077)
	holdStops()
	if err := doorLimits(); err != nil {
		report.Fail(err)
		return refusal
	}
	doorWho = os.Getenv("SUDO_USER")
	home, asked, err := doorEnvironment()
	if err != nil {
		return doorRefused(refusal, err)
	}
	// The caller's directory is its own, and none of the deploy user's business.
	_ = os.Chdir(home)
	// A rendered file holds the project's environment, so it goes first, whatever comes
	// of the request: nothing of it stays behind a refusal.
	bound := judgeBound(args)
	var rendered map[string]any
	var renderErr error
	switch {
	case len(args) >= 3 && args[0] == "compose":
		rendered, renderErr = takeFile(doorWho, args[2], nil)
	case len(args) == 2 && args[0] == "entries":
		rendered, renderErr = takeFile(doorWho, args[1], nil)
	case len(args) >= 3 && args[0] == "judge":
		rendered, renderErr = takeFile(doorWho, args[2], bound)
	}
	settings, err := remote.DoorSettingsOf(doorWho)
	if err == nil {
		err = doorServes()
	}
	if err != nil {
		return refuseSettings(report.Default(), doorWho, refusal, err)
	}
	policy, err := doorPolicy(doorWho, settings)
	if err != nil {
		return refuseSettings(report.Default(), doorWho, refusal, err)
	}
	// This process recorded as one of the door's runs for its user, once the user is one here, in
	// the deploy user's own directory, before anything the door runs.
	done, unrecorded := recordThisRun(doorWho)
	defer done()
	if err := doorGroupHeld(); err != nil {
		return doorRefused(refusal, err)
	}
	// From here every refusal is recorded, the space's own included.
	doorLog = filepath.Join(policy.Space, "refused.log")
	if err := doorFewFiles(); err != nil {
		return doorRefused(refusal, err)
	}
	if err := refuseUnguarded(report.Default(), policy.Space); err != nil {
		return refusal
	}
	// The firewall request answers whatever the load left, for a release to pass W0001 on.
	if len(args) != 1 || args[0] != "firewall" {
		if err := refuseUnloaded(report.Default(), remote.FirewallMark); err != nil {
			return refusal
		}
	}
	// A project user with no key left logs in no more, and what it left running gets nothing
	// from the door either (KeysRemoveScript ends it).
	keysAt, _ := os.Stat(remote.DoorKeysFile(doorWho))
	releases, err := remote.ReleaseSettings()
	if err != nil {
		return refuseSettings(report.Default(), doorWho, refusal, err)
	}
	proxy, err := serverProxy(home)
	if err != nil {
		return refuseSettings(report.Default(), doorWho, refusal, err)
	}
	claims, err := projectClaims(claimsStoreUnder(releases.Root, nil), policy.Project)
	if err != nil {
		return doorRefused(refusal, fmt.Errorf("refused: the project's uid claims: %w", err))
	}
	policy.ProjectUIDs = claimedUIDs(claims)
	policy.EnvUID = func(name string) (uint32, bool) { return envUID(claims, name) }
	side := &doorSide{handedOver: handedOver(args), policy: policy, claims: claims, uidRoot: releases.Root, imagesRoot: releases.Root, real: realDocker(), env: os.Environ(), proxy: proxy, vets: settings.Vets, keysAt: keysAt, keysFile: remote.DoorKeysFile(doorWho), unrecorded: unrecorded, asked: asked, bound: bound}
	lines := activity.DoorLines
	if settings.ActivityLines != nil {
		lines = *settings.ActivityLines
	}
	side.lines = func(id string) *doorLines {
		return newDoorLines(serverActivityLog(), doorProject(releases, doorWho, id, lines), doorWho, policy.Project, id, asked.Op, doorAskedWord(args), bound)
	}
	if code := side.begin(serverDoorUsers(), args); code != 0 {
		return code
	}
	return side.answer(args, rendered, renderErr)
}

// begin is a request's start, args its words: the user still asking (stillAsked: with no key
// left, or an end pending, what a removed key left running gets nothing), then the live users'
// list rewritten, the vets' to read, a user under door: users: given its id first when it has
// none (doorUsers.idAtStart), its writer made (lines) with the id, and the user's id and
// generations taken from users. Its code is the
// request's exit, 0 to go on, a judge's by the kind of what refused it (doorExit): a wait for the
// list's lock that ran out said by startFailed, as its other failures.
func (s *doorSide) begin(users doorUsers, args []string) int {
	users.bound = s.bound
	s.judging, s.byKind = isJudge(args), answersByKind(args)
	if err := s.stillAsked(); err != nil {
		return s.refused(fmt.Errorf("refused: %w", err))
	}
	var err error
	if s.projectID, err = users.idAtStart(s.policy.Project); err != nil {
		return s.startFailed(err)
	}
	// The request's writer, once it has the id its lines carry, before the list's rewrite, whose
	// wait given up is then written as any.
	if s.lines != nil {
		s.writer = s.lines(s.projectID)
		doorWriter = s.writer
	}
	if err := users.rewrite(); err != nil {
		return s.startFailed(err)
	}
	s.liveUsers = door.LiveUsersOf(users.dir)
	s.gens = generations{doorDir: users.dir, bound: s.bound}
	return 0
}

// builderTiming is the side's builder waits (builderTiming.orServer), the lock's bounded by
// what is left of a judge's shared bound when that is less.
func (s *doorSide) builderTiming() builderTiming {
	t := s.timing.orServer()
	t.lock = s.bound.within(t.lock)
	return t
}

// startFailed refuses a request whose start failed on what the door keeps for its users (the
// live users' list, a project's record of its starts: err), and is its exit by err's kind
// (exitOf): a wait that gave up as every refusal's (doorRefusedOn); the door's settings or its
// users' ids that do not read (remote.DoorUnread, what doorServes judges) by W0014; anything
// else by W0015, for the admin. The whole error goes to the refusals' log alone: it names the
// deploy user's paths.
func (s *doorSide) startFailed(err error) int {
	l := s.logger()
	var unread *remote.DoorUnread
	said := report.DoorRecordsUnwritten
	switch {
	case doorKindOf(err) == waitRanOut:
		return doorRefusedOn(l, s.exitOf(err), err)
	case errors.As(err, &unread):
		said = report.DoorConfigUnread
	}
	what, words := withVetWords(fmt.Sprintf("refused: %v", err), err)
	doorRefuse(refusalLine{kind: doorKindOf(err), code: said.ID}, what, func() {
		sayVetWords(l, words)
		l.SayForAdmin(report.ErrorLevel, said)
	})
	return s.exitOf(err)
}

// judgeBound is the one bound a request's waits share, from its start, for a judge (args its
// words): an ask, its caller waiting doorAskWait at most, so every wait of its side, one after
// another, shares waitBound; nil for any other request, each wait its own bound.
func judgeBound(args []string) *sharedBound {
	if isJudge(args) {
		return newSharedBound(waitBound)
	}
	return nil
}

// answer is the door's answer to a request, args its words (none of them trusted), rendered
// the file a compose request handed over: each request by its shape, anything else refused.
func (s *doorSide) answer(args []string, rendered map[string]any, renderErr error) int {
	s.handedOver = handedOver(args)
	if len(args) == 0 {
		return s.refused(errors.New("refused: no request"))
	}
	switch args[0] {
	case "entries":
		if renderErr != nil {
			return s.refused(renderErr)
		}
		return s.entries(rendered)
	case "mnt":
		if len(args) == 2 {
			return s.mnt(args[1])
		}
	case "entry":
		if len(args) == 4 {
			return s.entry(args[1], args[2], args[3] == "file")
		}
	case "clone":
		if len(args) == 2 {
			return s.clone(args[1])
		}
	case "mark":
		if len(args) == 3 {
			return s.mark(args[1], args[2])
		}
	case "compose":
		if len(args) < 5 {
			return s.refused(errors.New("refused: no compose command"))
		}
		if renderErr != nil {
			return s.refused(renderErr)
		}
		return s.compose(args[1], rendered, args[3], args[4], args[5:])
	case "judge":
		if len(args) == 5 || len(args) == 6 && args[5] == "images" {
			if renderErr != nil {
				return s.refused(renderErr)
			}
			return s.judge(args[1], rendered, args[3], args[4], len(args) == 6)
		}
	case "down":
		if len(args) >= 2 {
			return s.downProject(args[1], args[2:])
		}
	case "request":
		if len(args) >= 3 {
			return s.request(args[1], args[2:])
		}
	case "sync-key":
		return s.syncKey(args[1:])
	case "firewall":
		if len(args) == 1 {
			return s.firewall()
		}
	case "uids":
		if len(args) == 2 {
			return s.uids(args[1])
		}
	case "free":
		if len(args) == 2 {
			return s.free(args[1])
		}
	case "uid-claims":
		if len(args) == 1 {
			return s.uidClaims(os.Stdout)
		}
	}
	return s.refused(errors.New("refused: not a request: " + strings.Join(args[:min(1, len(args))], " ")))
}

// firewall answers whether the server's firewall is loaded as devopsy loads it, for a project
// user's release (warnDoorFirewall): the deploy user's own read as root (firewallAnswer, the
// one a deploy user's release makes), a fixed script, no argument of the caller's and none of
// its environment, through the real client. It answers right, wrong or unknown, nothing more:
// what is wrong is the admin's to read (--server-info).
func (s *doorSide) firewall() int {
	if firewallMarked(remote.FirewallMark) != nil {
		// No load of the door's went in: every other request refuses (refuseUnloaded).
		fmt.Println(firewallUnloaded)
		return 0
	}
	allow, door := firewallAllowed()
	fmt.Println(firewallAnswer(setupHost{}, s.real, allow, door))
	return 0
}

// syncKey is --sync-key for the caller: its sync keys (remote.DoorSyncKeysFile), never its
// keys, each line the door's own (remote.SyncKeyLine: the id's and the key's form checked,
// its options and expiry the door's), for an environment in the caller's tree. A sync's gate
// there is no boundary, the tree being the caller's: what a sync key may do runs as the
// caller, so it does nothing the caller cannot already.
func (s *doorSide) syncKey(args []string) int {
	if len(args) == 6 && args[0] == "add" && !s.policy.InTree(args[2]) {
		return s.refused(fmt.Errorf("refused: a sync key for %s, outside %s's tree", args[2], s.policy.User))
	}
	// A user's end drops its sync keys and makes its keys file anew under this lock
	// (endProjectUser): a request begun before it, past its sudo, which no end reaches, finds
	// that file changed and adds none.
	if err := editSyncKeys(remote.DoorSyncKeysFile(s.policy.User), selfPath(), args, time.Now(), s.stillAsked, s.syncKeyFact); err != nil {
		return s.refused(fmt.Errorf("refused: %w", err))
	}
	return 0
}

// stillAsked says whether the request's user is still as the request found it: its keys file
// the same (keysAt), a key left in it, no end of its processes pending (remote.DoorEndingFile).
// A user's end renews its keys file and kills its processes, never the door's, which are the
// deploy user's: a request begun before, past its sudo (one parked on a registry's copy for
// days), finds the file changed, and acts no further. Every request asks before it acts on the
// user's behalf: before Docker or compose runs, before what the door keeps for the user is
// written (whileAUser), before a sync key goes in. A key added meanwhile renews the file too,
// so such a request is refused and asked again: for now (forNow), every other answer a refusal
// (report.Refused).
func (s *doorSide) stillAsked() error {
	if s.keysFile == "" {
		return nil
	}
	now, err := os.Stat(s.keysFile)
	if err != nil || !remote.KeysLeft(s.keysFile) {
		return report.Refused(errors.New(s.policy.User + " has no key left"))
	}
	if s.keysAt == nil || !os.SameFile(now, s.keysAt) || !now.ModTime().Equal(s.keysAt.ModTime()) || now.Size() != s.keysAt.Size() {
		return forNow{errors.New(s.policy.User + "'s keys changed during this request: ask again")}
	}
	if _, err := os.Lstat(remote.DoorDestroyingFile(s.policy.User)); err == nil {
		return report.Refused(errors.New(s.policy.User + " is being removed with all it holds"))
	}
	for _, mark := range []string{remote.DoorEndingFile(s.policy.User), remote.DoorRemovingFile(s.policy.User)} {
		if _, err := os.Lstat(mark); err == nil {
			return report.Refused(errors.New("a removal of " + s.policy.User + "'s did not complete: the next listing or edit of its keys completes it"))
		}
	}
	return nil
}

// guards is the one judgment of a mount that guards the door's space: it takes no setuid file
// (nosuid) and no device node (nodev).
func guards(nosuid, nodev bool) bool { return nosuid && nodev }

// refuseUnguarded refuses, through l, a request on a door whose space is not guarded
// (spaceGuarded), recorded (doorRefuse) and its error returned, nil when it is: the project user
// asking can only pass it on, so it is told the code for the server's admin and no way out
// (report.SpaceUnguarded), which the admin finds with its fix in --server-info.
func refuseUnguarded(l *report.Logger, space string) error {
	err := spaceGuarded(space)
	if err != nil {
		doorRefuse(refusalLine{kind: couldNotTell, code: report.SpaceUnguarded.ID}, err.Error(), func() { l.SayForAdmin(report.ErrorLevel, report.SpaceUnguarded) })
	}
	return err
}

// refuseUnloaded refuses a door while the project users' firewall is not loaded, recorded
// (doorRefuse), by the mark its
// last load that went in left (mark, remote.FirewallMark): missing (a load that failed, at boot
// too) or another kind's. The project user is told W0001 for the admin, no way out of its own.
// A flush by root leaves the mark, and logins stay open: --server-info and a release's check
// read the chains themselves.
func refuseUnloaded(l *report.Logger, mark string) error {
	err := firewallMarked(mark)
	if err != nil {
		doorRefuse(refusalLine{kind: couldNotTell, code: report.FirewallNotLoaded.ID}, err.Error(), func() { l.SayForAdmin(report.ErrorLevel, report.FirewallNotLoaded) })
	}
	return err
}

// firewallMarked says why the project users' firewall is not loaded by mark, its last load's
// (remote.FirewallMark): missing, or another kind's; nil when the door's.
func firewallMarked(mark string) error {
	data, err := os.ReadFile(mark)
	switch {
	case err != nil:
		return fmt.Errorf("refused: no firewall loaded (%w)", err)
	case strings.TrimSpace(string(data)) != remote.FirewallDoor:
		return fmt.Errorf("refused: the firewall loaded is %q, not the door's", strings.TrimSpace(string(data)))
	}
	return nil
}

// spaceGuarded refuses a door whose space is not on a mount with nosuid and nodev: there a
// container's setuid file crosses projects and a crafted tar reaches root, so the door does
// nothing rather than half its promise. It asks the kernel of the path itself (statfs) at every
// request, which no table's escaping or order can mislead, while --project-users setup reads
// the host's /proc/mounts (spaceMount), under a host root in its tests, to tell also whose
// mount the space is on (its own mount point or not), which statfs does not say; both judge
// the options by guards, so they never disagree on what guarded means.
func spaceGuarded(space string) error {
	nosuid, nodev, err := mountGuards(space)
	if err != nil {
		return fmt.Errorf("the project users' directory %s: %w", space, err)
	}
	if !guards(nosuid, nodev) {
		return fmt.Errorf("the project users' directory %s is not on a mount with nosuid and nodev", space)
	}
	return nil
}

// doorPolicy reads what the host says of a project user.
func doorPolicy(who string, s remote.DoorUser) (door.Policy, error) {
	u, err := user.Lookup(who)
	if err != nil {
		return door.Policy{}, err
	}
	tree := s.Tree
	if tree == "" {
		tree = filepath.Join(u.HomeDir, s.Project)
	}
	deploy, err := currentUser()
	if err != nil {
		return door.Policy{}, err
	}
	ids := hostIDs(deploy, s.Users)
	// The projects this one's names stop at: a request is refused rather than judged without
	// them, which would take a deploy project's names for this one's.
	r, err := remote.ReleaseSettings()
	if err != nil {
		return door.Policy{}, err
	}
	others, err := otherProjects(s, r.Root)
	if err != nil {
		return door.Policy{}, fmt.Errorf("refused: %w", err)
	}
	p := door.Policy{
		Project: s.Project, User: who, UID: u.Uid, Space: s.Space, Tree: tree, Joinable: s.Joinable, Roles: s.Roles,
		ShutdownPriority: s.ShutdownPriority,
		ForbiddenIDs:     ids, Others: others, Labels: s.Labels,
	}
	p.Images, p.Names = claimedImages(p.ImagesFile())
	return p, nil
}

// otherProjects are the server's projects but this one: what the door's users hold, and
// what the deploy user's release root does (serverProjects, an error when it does not
// read). Names are flat, so a longer one is out of this project's reach
// (door.Policy.OwnName).
func otherProjects(s remote.DoorUser, root string) ([]string, error) {
	ps, err := serverProjects(s.Others, root)
	if err != nil {
		return nil, err
	}
	var others []string
	for _, p := range ps {
		if p != s.Project {
			others = append(others, p)
		}
	}
	return others, nil
}

// hostIDs are ids no container may run as: the deploy user's (deploy, from its passwd entry,
// never this process's ids: the door's group is sudo's -g), the door's users', devopsy's two
// groups, and the Docker socket's group. Other system accounts stay usable: images take low
// ids of their own, and nobody logs in as those.
func hostIDs(deploy *user.User, users []string) []int {
	var ids []int
	add := func(vs ...string) {
		for _, v := range vs {
			if id, err := strconv.Atoi(v); err == nil {
				ids = append(ids, id)
			}
		}
	}
	add(deploy.Uid, deploy.Gid)
	for _, name := range users {
		if u, err := user.Lookup(name); err == nil {
			add(u.Uid, u.Gid)
		}
	}
	for _, name := range []string{remote.DoorGroup, remote.DoorRunGroup} {
		if g, err := user.LookupGroup(name); err == nil {
			add(g.Gid)
		}
	}
	if fi, err := os.Stat(dockerSocket); err == nil {
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			ids = append(ids, int(st.Gid))
		}
	}
	sort.Ints(ids)
	return slices.Compact(ids)
}

// takeFile reads a rendered file by the caller's rights, and removes it: a file that does not
// read, or reads as no JSON, kept the door from telling, a failure to read in its words.
func takeFile(who, path string, bound *sharedBound) (map[string]any, error) {
	out, err := doorAnswer(doorRead(who, "take", path), maxRendered, bound.cut("reading the rendered file", doorReadWait))
	if err != nil {
		return nil, waitOr(err, errors.New("cannot read the rendered file as this project's user"))
	}
	d := json.NewDecoder(bytes.NewReader(out))
	// A large number stays as written: compose reads what this writes back.
	d.UseNumber()
	file := map[string]any{}
	if err := d.Decode(&file); err != nil {
		return nil, fmt.Errorf("cannot read the rendered file as JSON: %w", err)
	}
	return file, nil
}

// capBuffer holds at most max bytes of what a read of a caller's file writes, and fails the
// write past them, which fails the read: a file a project user names, however large, takes no
// more of the host's memory than the door would ever use of it, and over says a write went
// past them. Its buffer is a field, never embedded: io.Copy would take the buffer's ReadFrom,
// past this Write.
type capBuffer struct {
	buf  bytes.Buffer
	max  int
	over bool
}

func (b *capBuffer) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > b.max {
		b.over = true
		return 0, errors.New("past what the door reads of a file")
	}
	return b.buf.Write(p)
}

func (b *capBuffer) Bytes() []byte { return b.buf.Bytes() }

// doorReadWait is how long a door request waits for a read as its project user (a path's
// resolution, a rendered file, its docker config): one held open (a FIFO the user names)
// would hold a process of the deploy user's for good, and many, the deploy user's process
// limit, which sshd's look at every project user's keys runs under.
const doorReadWait = time.Minute

// maxRendered, maxLogins, maxPath, maxEnvironments, maxRecord and maxUserConfig are what the
// deploy user reads at most of a project user's answer: a rendered compose file, a project's
// docker config, a path's resolution, its environments for --server-info, a release's record
// and its user-level config; maxManifest of a registry's manifest or index, which the door
// holds whole (a registry's own limit is 4 MiB).
const (
	maxRendered     = 8 << 20
	maxLogins       = 1 << 20
	maxPath         = 64 << 10
	maxEnvironments = 4 << 20
	maxManifest     = 4 << 20
	maxRecord       = 1 << 20
	maxUserConfig   = 1 << 20
)

// logins leaves a project's registry logins alone in a directory of the door's, read once
// per request. Never its own directory: Docker's CLI loads plugins and helpers from there,
// which would run the project's own program as the deploy user.
func (s *doorSide) logins(config string) (string, error) {
	return s.loginsDir.get(func() (string, error) { return s.writeLogins(config) })
}

// writeLogins writes the logins' directory (logins).
func (s *doorSide) writeLogins(config string) (string, error) {
	out, err := doorAnswer(s.read("cat", config), maxLogins, s.bound.cut("reading the project's logins", doorReadWait))
	// Logins that do not read are none, but a read the request's time ended tells nothing.
	if w := waitOr(err, nil); w != nil {
		return "", w
	}
	auths := map[string]map[string]string{}
	if err == nil {
		var parsed struct {
			Auths map[string]struct {
				Auth string `json:"auth"`
			} `json:"auths"`
		}
		if json.Unmarshal(out, &parsed) == nil {
			for k, v := range parsed.Auths {
				auths[k] = map[string]string{"auth": v.Auth}
			}
		}
	}
	dir := door.LoginsDirOf(s.policy.Space, s.policy.Project)
	return dir, s.whileAUser(func() error { return writeAuths(dir, auths, s.proxy) })
}

// writeAuths writes a project's logins' directory, dir, holding auths alone and, when the
// server has one, its proxy, which a build's RUN steps get.
func writeAuths(dir string, auths map[string]map[string]string, proxy dockerProxy) error {
	if err := doorDir(filepath.Dir(dir), 0o700); err != nil {
		return err
	}
	return writeDockerConfig(dir, map[string]any{"auths": auths}, proxy)
}

// writeDockerConfig writes dir, a Docker config directory of the door's, holding config and the
// server's proxy (nil for none) alone: renamed into place, so that a request beside this one
// reads one file or the other, whole. dir's parent is its caller's: the space itself for one,
// which every project user goes through.
func writeDockerConfig(dir string, config map[string]any, proxy dockerProxy) error {
	if err := doorDir(dir, 0o700); err != nil {
		return err
	}
	if proxy != nil {
		config["proxies"] = map[string]dockerProxy{"default": proxy}
	}
	data, err := json.Marshal(config)
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, ".config.json."+strconv.Itoa(os.Getpid()))
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, "config.json"))
}

// profileArgs are compose's --profile flags for profiles, a comma-separated list: a profile
// that is not one of compose's names is left out.
func profileArgs(profiles string) []string {
	var args []string
	for _, p := range strings.Split(profiles, ",") {
		if composeProfile.MatchString(p) {
			args = append(args, "--profile", p)
		}
	}
	return args
}

// composeEnv is the environment every compose the door runs gets: compose reads its logins,
// helpers and plugins from DOCKER_CONFIG, the deploy user's own ~/.docker when unset, so a
// build gets the project's logins (from its docker config, config) and anything else an empty
// one, or one with the server's proxy alone, which compose gives the containers it creates.
func (s *doorSide) composeEnv(config string, build bool) ([]string, error) {
	of := s.noLogins
	if build {
		of = func() (string, error) { return s.logins(config) }
	}
	dir, err := of()
	if err != nil {
		return nil, err
	}
	return append(slices.Clone(s.env), "DOCKER_CONFIG="+dir), nil
}

// noLogins is a Docker config directory for a compose that needs no logins: emptyConfig's, or on
// a server with a proxy a directory of its own (<space>/docker-proxy) holding that proxy.
func (s *doorSide) noLogins() (string, error) {
	if s.proxy == nil {
		return s.emptyConfig()
	}
	dir := filepath.Join(s.policy.Space, "docker-proxy")
	return dir, writeDockerConfig(dir, map[string]any{}, s.proxy)
}

// networkEnv is the door's environment with the server's proxy, for a vet and
// the util image's builds; registry clients and a project's builds get it with their builder's
// environment (builder). Never in s.env, compose's at every other verb: a name set there is one exec and run could no longer be given by name alone
// (door.TakeEnvValues).
func (s *doorSide) networkEnv() []string { return append(slices.Clone(s.env), s.proxy.env()...) }

// emptyConfig is a Docker config directory with nothing in it, the deploy user's and closed to
// writes (<space>/docker-empty), for a compose that needs no logins.
func (s *doorSide) emptyConfig() (string, error) {
	dir := filepath.Join(s.policy.Space, "docker-empty")
	if err := doorDir(dir, 0o500); err != nil {
		return "", err
	}
	return dir, os.Chmod(dir, 0o500)
}
