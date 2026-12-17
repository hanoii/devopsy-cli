package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/images"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// A sync, operator side: devopsy @<child> --sync, and the first release
// of a child. See remote/sync.go for the sessions and scripts.

// syncJob is a sync about to run.
type syncJob struct {
	child, parent *remote.Target
	// asked is the job's kind, what asked a wait of each script it builds (remote.AskedEnv):
	// activity.KindSync, KindReset, KindRelease or KindInherit, set where the job is made.
	asked string
	// projectName and parentName are the compose projects of child and
	// parent.
	projectName, parentName string
	// sameHost: no SSH between the servers, one container copies.
	sameHost bool
	// to and port are where the parent's server reaches the child's
	// (user@hostname), when they differ.
	to, port string
	// first: the child's first release, with no data of its own yet. Its
	// inherited variables are written before the upload, so the variables
	// check sees them, and stay if the sync fails: the next release is a
	// first one again. A re-sync inherits before the holder too, into a
	// pending file the sync reads and moves into place on go, so a failed
	// one leaves the child's own values with its own data.
	first bool
	// id is the sync's (remote.SyncIDEnv), chosen here: its pending
	// inherited variables are written before the holder runs.
	id string
	// reset wipes the child at the copy's first write (--reset).
	reset bool
	// images are the parent's data's windows (images.Set.ParentData), read
	// in the preflight: the child's side checks and takes them over, the
	// push refuses when they changed since.
	images string
	// inherit is the keys the inherit: of the parent's current release
	// names (remote.ParseInherit), read in the preflight, never what the
	// checkout's names, then, once inheritVars wrote them, of those the
	// keys the child takes (take).
	inherit []string
	// takes is what a release takes from its parent, by its checkout's config (remote.Inherits),
	// when takesKnown; otherwise the child's server reads its current release's
	// (remote.InheritWriteScript).
	takes      []string
	takesKnown bool
	// untaken are the keys the parent passes on that the child's release does not take, and
	// unpassed those it takes that the parent's release does not pass on (take): named, never
	// written.
	untaken, unpassed []string
	// key and pub are the sync key's halves (remote.NewSyncKey), across
	// servers: the holder authorizes pub, the push gets key on its stdin.
	key []byte
	pub string
	// parentProjectUser: the parent's user is a project user, which the
	// child's must be too (remote.KindsDiffer).
	parentProjectUser bool
}

// take keeps of what the parent passes on (job.inherit) only the keys the child's release
// takes from its parent (takes, as the write reported them): the parent's server chooses none
// of them.
func (job *syncJob) take(takes []string) {
	var kept []string
	job.untaken, job.unpassed = nil, nil
	for _, k := range job.inherit {
		if slices.Contains(takes, k) {
			kept = append(kept, k)
		} else {
			job.untaken = append(job.untaken, k)
		}
	}
	for _, k := range takes {
		if !slices.Contains(job.inherit, k) {
			job.unpassed = append(job.unpassed, k)
		}
	}
	job.inherit = kept
}

// sayNotInherited names, in one message, the keys one side names that the child does not
// inherit, by why: the parent passes them on and the child's release does not take them, the
// child's release takes them and the parent's does not pass them on, or the parent sets none
// (unset, which a parent may leave on purpose: a login open on prod). Info: each is a choice.
func (job *syncJob) sayNotInherited(log *report.Logger, unset []string) {
	c, p := job.child, job.parent
	var why []string
	if len(job.untaken) > 0 {
		why = append(why, fmt.Sprintf("%s: not taken by @%s's release (%s's inherit: in its config)", strings.Join(job.untaken, ", "), targetRef(c), c.Parent))
	}
	if len(job.unpassed) > 0 {
		why = append(why, fmt.Sprintf("%s: not passed on by @%s's current release (its inherit:)", strings.Join(job.unpassed, ", "), targetRef(p)))
	}
	if len(unset) > 0 {
		why = append(why, fmt.Sprintf("%s: set nowhere on @%s", strings.Join(unset, ", "), targetRef(p)))
	}
	if len(why) > 0 {
		log.Say(report.InfoLevel, "not inherited from @"+targetRef(p)+":", why)
	}
}

// sameServer sets what a child's side needs of where its parent is: on
// its own server, that it is (remote.SyncOptions.SameServer); across
// servers the sync key's public half; and the parent's kind either way.
func (job *syncJob) sameServer(o *remote.SyncOptions) *remote.SyncOptions {
	if job.sameHost {
		o.SameServer = true
	} else {
		o.Key = job.pub
	}
	o.ParentProjectUser = job.parentProjectUser
	return o
}

// maxEnvString is Linux's limit on one string of a process environment, KEY=value and its
// NUL (MAX_ARG_STRLEN, 32 pages of 4 KiB).
const maxEnvString = 128 * 1024

// inheritable is why key k's value v cannot be inherited, nil when it can: a process
// environment holds no NUL and no string over maxEnvString, so in the child the value would
// fail every command that runs with its variables, the exec of docker first.
func inheritable(k, v string) error {
	switch {
	case strings.IndexByte(v, 0) >= 0:
		return fmt.Errorf("%s's value holds a NUL byte, which no process environment holds", k)
	case len(k)+len(v)+2 > maxEnvString:
		return fmt.Errorf("%s's value is over 128 KiB, more than a process environment holds in one variable", k)
	}
	return nil
}

// nearestValue is key k's value in a source's levels (readParent's), nearest first, as the
// child's inherit.env takes it.
func nearestValue(levels map[string]map[string]string, k string) (string, bool) {
	for _, l := range []string{"shared", "inherit", "instance", "project"} {
		if v, ok := levels[l][k]; ok {
			return v, true
		}
	}
	return "", false
}

// staleInherit is the age past which another sync's pending inherited
// variables are a leftover: longer than any wait for the release lock.
const staleInherit = time.Hour

// syncPreflight checks a sync of p, c's parent, into c can start, before
// anything changes: c is a child with a run step, p released; across servers, a child the parent's server can
// reach, and the sync's key pair; with the child's facts (a release's
// check), both sides of one kind and the child's host keys there.
func syncPreflight(c, p *remote.Target, projectName, asked string, child *remote.Current) (*syncJob, error) {
	reset := asked == activity.KindReset
	if c.Parent == "" {
		return nil, fmt.Errorf("@%s is not a child: environment %s has no parent: in %s", targetRef(c), c.Name, cmp.Or(c.File, "the project's config"))
	}
	if p == nil {
		return nil, fmt.Errorf("environment %s: its parent %s is not resolved", c.Name, c.Parent)
	}
	if c.Release == nil || len(remote.StepArgs(c.Release.Run)) == 0 {
		return nil, errors.New(missingSteps(c, "release"))
	}
	// The sync's id is the invocation's (remote.Op): one invocation holds one sync, and both
	// servers' activity lines then carry it.
	job := &syncJob{child: c, parent: p, asked: asked, projectName: projectName, parentName: p.ComposeName(), id: remote.Op, reset: reset}
	job.sameHost = sameHost(c.Host, p.Host)
	// Addresses that resolve apart may still be one machine: a marker the parent's check
	// writes says so, once read back through the child's address (sameMachine).
	probe := !job.sameHost && oneUser(c.Host, p.Host)
	if !job.sameHost {
		user, hostname, port, err := remote.ChildAddress(c.Host)
		if err != nil {
			return nil, err
		}
		job.to, job.port = hostname, port
		if user != "" {
			job.to = user + "@" + hostname
		}
		if job.key, job.pub, err = remote.NewSyncKey(); err != nil {
			return nil, err
		}
		job.pub = strings.TrimPrefix(job.pub, "ssh-ed25519 ")
	}
	// The parent's devopsy must have what the push needs, checked in this
	// session already open, before the holder stops anything on the
	// child or a first release uploads.
	var out bytes.Buffer
	pushEnv := map[string]string{}
	if reset {
		pushEnv[remote.SyncResetEnv] = "1"
	}
	if !job.sameHost {
		pushEnv[remote.SyncKeyedEnv] = "1"
	}
	// The push also checks a restore's mark on the child (copiesService),
	// which came with restoreMarkNeed: a parent without it would clear the
	// mark over what it does not copy.
	needs := append(remote.Needs(remote.PushScript(p, job.parentName, pushEnv)), restoreMarkNeed)
	check := remote.ParentCheckScript(p, job.parentName, job.asked, needs)
	if probe {
		check += remote.SameMachineMark(job.id)
	}
	// Named by its address alone: whether it is the parent takes the probe, which reads the
	// check's output.
	if err := parentCheck(p, check, &out); err != nil {
		return nil, err
	}
	if probe && sameMachine(c, job.id, remote.ParseSameMark(out.String())) {
		job.sameHost = true
		job.to, job.port, job.key, job.pub = "", "", nil, ""
	}
	cur := remote.ParseCurrent(out.String())
	job.images = remote.ParseParentData(out.String())
	job.inherit = remote.ParseInherit(out.String())
	job.parentProjectUser = cur.ProjectUser
	// What the child's check read already (a release's): refused before
	// the upload. Otherwise the holder refuses, before it stops anything.
	if child != nil {
		if child.ProjectUser != cur.ProjectUser {
			return nil, &report.Failure{Msg: remote.KindsDiffer(cur.ProjectUser), Remedies: []report.Remedy{remote.KindsFix()}}
		}
		if !job.sameHost && !child.HostKeys {
			return nil, fmt.Errorf("@%s's server's sshd host keys are not in /etc/ssh: the parent's server could not check it is that one", targetRef(c))
		}
	}
	switch {
	case !cur.Current:
		return nil, &report.Failure{Msg: fmt.Sprintf("the parent @%s (%s:%s) has no current release", targetRef(p), p.Host, p.Path), Remedies: []report.Remedy{report.Fix("release it first:", "devopsy @"+remote.HintAddress(p)+" --release")}}
	case cur.Importing:
		return nil, &report.Failure{Msg: fmt.Sprintf("an import into the parent @%s (%s:%s) is running: sync once it is done", targetRef(p), p.Host, p.Path), Remedies: []report.Remedy{remote.SeeHint(targetRef(p), "it", "--status")}}
	case cur.Mark.IsImport():
		return nil, &report.Failure{Msg: fmt.Sprintf("the import of %s into the parent @%s (%s:%s) did not complete: complete it, then sync", cur.Mark.From, targetRef(p), p.Host, p.Path), Remedies: remote.ImportFixes(remote.HintAddress(p), cur.Mark.From, p.Parent != "")}
	case cur.Mark.IsRestore():
		return nil, &report.Failure{Msg: fmt.Sprintf("the restore of snapshot %s into the parent @%s (%s:%s) did not complete: complete it, then sync", cur.Mark.From, targetRef(p), p.Host, p.Path), Remedies: remote.RestoreFixes(remote.HintAddress(p), cur.Mark.From, p.Parent != "")}
	case cur.Mark != nil:
		return nil, &report.Failure{Msg: fmt.Sprintf("the parent @%s (%s:%s) holds data from a sync that did not complete", targetRef(p), p.Host, p.Path), Remedies: []report.Remedy{report.Fix("sync it first:", "devopsy @"+remote.HintAddress(p)+" --sync")}}
	}
	return job, nil
}

// sameMachine says whether the child's address reaches the machine the parent's check wrote
// sync id's marker on: its content read back there. A machine that never saw the marker
// cannot answer with it, so a child elsewhere, a hostile one included, is never taken for
// the parent's server, which would then copy into a directory the child names.
func sameMachine(c *remote.Target, id, mark string) bool {
	if mark == "" {
		return false
	}
	var out bytes.Buffer
	if code, err := (remote.Call{Target: c, Script: remote.SameMachineProbe(id), Stdin: bytes.NewReader(nil), Stdout: &out}).Run(context.Background()); err != nil || code != 0 {
		return false
	}
	return strings.TrimSpace(out.String()) == mark
}

// oneUser says whether two SSH destinations log in as one user, as ssh -G resolves them: the
// marker sameMachine reads is that user's alone, root aside, and two users on one machine are
// two kinds of sync (KindsDiffer) or none devopsy makes.
func oneUser(a, b string) bool {
	ea, errA := remote.SSHEffective(a)
	eb, errB := remote.SSHEffective(b)
	return errA == nil && errB == nil && ea["user"] == eb["user"]
}

// sameHost reports whether two SSH destinations are one server: the same
// string, or the same user, hostname and port for ssh -G.
func sameHost(a, b string) bool {
	if a == b {
		return true
	}
	ea, err := remote.SSHEffective(a)
	if err != nil {
		return false
	}
	eb, err := remote.SSHEffective(b)
	if err != nil {
		return false
	}
	for _, k := range []string{"user", "hostname", "port"} {
		if ea[k] != eb[k] {
			return false
		}
	}
	return ea["hostname"] != ""
}

// runSyncSession runs script, a holder (HolderScript, or ActivateScript
// with a sync when release) on the child's server; once it prints the
// marker, the push session on the parent's, then go or abort to the
// holder. The holder's exit code is the result.
func runSyncSession(job *syncJob, script string, release bool, rlog *releaseLog) int {
	// An error said here, this devopsy's or the server's proven one, is the session's end
	// (sayEnded).
	var erred atomic.Bool
	log := report.Default().Tee(func(line string) {
		rlog.Line(line)
		if strings.HasPrefix(line, report.Head(report.ErrorLevel)) {
			erred.Store(true)
		}
	})
	partial := func() {
		log.Say(report.WarnLevel, "@"+targetRef(job.child)+" may hold a partial copy now", nil, report.Hint("this shows whether it does:", "devopsy @"+targetRef(job.child)+" --status"), report.Fix("", "devopsy @"+remote.HintAddress(job.child)+" --sync"))
	}
	// An *os.File, so the holder's ssh reads it directly: devopsy writes go
	// or abort, and nothing waits on a copy if the holder ends first.
	r, w, err := os.Pipe()
	if err != nil {
		log.Fail(err)
		return 1
	}
	defer r.Close()
	defer w.Close()
	// The child's and the parent's sessions mark their rows alike wide.
	remote.MarkApart(job.child, job.parent)
	shown := remote.Show(job.child)
	out, errOut := shown.Out, shown.Err
	// The marker comes on stderr, proven, and Call.Run's reader hands it to marks (Call.Marks)
	// before the stream shows the lines: holders print on one stream.
	marker := make(chan string, 1)
	marks := map[string]func(string){remote.SyncMarker: func(rest string) {
		select {
		case marker <- rest:
		default:
		}
	}}
	flush := shown.Flush
	type result struct {
		code int
		err  error
	}
	done := make(chan result, 1)
	// Beats until the answer: the holder's watcher passes on none of
	// them.
	stopBeat := heartbeat(w)
	defer stopBeat()
	// Ended by devopsy only: before the marker on an interrupt, and when
	// devopsy returns while it still runs (a second Ctrl-C).
	holderCtx, endHolder := context.WithCancel(context.Background())
	defer endHolder()
	// cutHolder ends the holder's session here and waits for it: devopsy's exit would leave its
	// ssh behind.
	cutHolder := func() {
		endHolder()
		<-done
	}
	// One clock for the holder and the push: the holder says nothing through the copy.
	silence := newSilence()
	defer silence.Stop()
	sigs, taken, stopSigs := interrupts(silence)
	defer stopSigs()
	go func() {
		code, err := remote.Call{Target: job.child, Script: script, Heartbeat: true, Stdin: r, Stdout: out, Stderr: errOut, Log: rlog, Beat: w, Marks: marks,
			ErrorSeen: &erred, Steered: true, Interrupted: taken, Silence: silence}.Run(holderCtx)
		done <- result{code, err}
	}()
	// Interrupted before the marker, devopsy answers cancel (read as abort,
	// the sync then cancelled where nothing was written) at once and
	// closes the holder's stdin, then waits for it, as for a release:
	// waiting for the lock, its watcher ends it; past it, it reads the
	// abort after its prepare and restores in this session; a release
	// before its switch is cancelled by its watcher. A second interrupt
	// ends the session. After the marker, the push ends first, so
	// nothing copies into the child once its services are back, then
	// the holder gets abort.
	// What a lost connection leaves depends on how far the holder got:
	// before the marker nothing copied (a release that syncs may have
	// switched, and goes back), after the answer the run step is the
	// server's.
	marked, answered := false, false
	// The push's exit when it failed after a copy that completed (the
	// parent's services not back): the child goes on, the command fails.
	pushFailed := 0
	var res result
	select {
	case res = <-done:
	case <-sigs:
		if release {
			log.Error("interrupted: cancelling the release on @" + targetRef(job.child) + ": it does not go live, and past its switch the previous release, if any, comes back")
		} else {
			log.Error("interrupted: aborting the sync into @" + targetRef(job.child) + ", which comes back as it was")
		}
		stopBeat()
		_, _ = w.WriteString(remote.SyncCancel + "\n")
		w.Close()
		slow := time.After(5 * time.Second)
		for {
			select {
			case <-done:
				flush()
				return 130
			case <-slow:
				// The holder reads the abort once its prepare ends, and
				// then restores what it stopped.
				log.Warn("the server is cancelling it, after the step it is in, and restores what it stopped", leavesNow)
			case <-sigs:
				cutHolder()
				flush()
				return 130
			}
		}
	case found := <-marker:
		marked = true
		// The id is the operator's own (job.id): a holder naming another is no session of
		// this sync's, and the push runs on the parent's server with job.id alone, the
		// marker giving only what the child's server knows (its base and host keys).
		base, rest, _ := strings.Cut(found, "\t")
		id, hostKeys, _ := strings.Cut(rest, "\t")
		if id != job.id {
			silence.Stop()
			log.Error("the session on @" + targetRef(job.child) + " named another sync than this one, " + strconv.Quote(id) + ": nothing copied, aborting the sync")
			stopBeat()
			_, _ = w.WriteString("abort\n")
			w.Close()
			select {
			case <-done:
			case <-sigs:
				cutHolder()
			}
			flush()
			return 1
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		now, endPush := context.WithCancel(context.Background())
		defer endPush()
		pushed := make(chan int, 1)
		go func() { pushed <- runPush(ctx, now, taken, job, base, hostKeys, rlog, silence, &erred) }()
		var code int
		interrupted := false
		select {
		case code = <-pushed:
		case <-sigs:
			interrupted = true
			log.Error("interrupted: stopping the copy from @" + targetRef(job.parent) + ", then aborting the sync")
			cancel()
			select {
			case code = <-pushed:
			case <-sigs:
				// A second one ends the sessions at once, the push's in its grace.
				endPush()
				<-pushed
				cutHolder()
				flush()
				return 130
			}
		case res = <-done:
			// The holder is gone (its server's connection dropped, its
			// session killed): it decided on its way out (or whatever
			// takes the child's lock next does), so nothing may copy
			// into the child any more, and nobody is left to answer.
			silence.Stop()
			why := fmt.Sprint(res.code)
			if res.err != nil {
				why = res.err.Error()
			}
			log.Error("the session on @" + targetRef(job.child) + " ended during the copy (" + why + "): stopping the copy from @" + targetRef(job.parent))
			cancel()
			<-pushed
			flush()
			partial()
			return cmp.Or(res.code, 1)
		}
		answer := "go\n"
		if code == 0 && !interrupted {
			// The log's word that the copy went through (remote.SyncCopied).
			rlog.Line(remote.SyncCopied + job.parent.Address)
		}
		if interrupted {
			answer = remote.SyncCancel + "\n"
		} else if code == sshLost {
			// The push's session is gone, not necessarily the push: what
			// the copy wrote decides, never the answer.
			answer = "abort\n"
			log.Say(report.ErrorLevel, lostSays(job.parent, "during the copy", "what the copy wrote decides how the sync ends on @"+targetRef(job.child)), nil, remote.SeeHint(targetRef(job.child), "how it ended", "--status"))
		} else if code == remote.PushRefusedExit {
			answer = remote.PushRefused + "\n"
		} else if code == remote.InterruptedExit {
			// Interrupted on its own server, said there: a cancel, never an error of this
			// devopsy's (past its first write, what the copy wrote decides anyway).
			answer = remote.SyncCancel + "\n"
		} else if code != 0 {
			answer = "abort\n"
			log.Error(fmt.Sprintf("the copy from @%s failed (%d): aborting the sync", targetRef(job.parent), code))
		}
		stopBeat()
		_, _ = w.WriteString(answer)
		w.Close()
		answered = !interrupted && code == 0
		if !interrupted {
			pushFailed = code
		}
		if interrupted {
			// The holder's ending is worth seeing, unless interrupted
			// again: a copy that had completed goes on there.
			select {
			case res = <-done:
				flush()
				if res.err == nil && res.code == 0 {
					// The copy had completed: the sync went on.
					rlog.Line(remote.SyncCopied + job.parent.Address)
					return 0
				}
			case <-sigs:
				cutHolder()
				flush()
			}
			return 130
		}
		// The run step is the server's now: an interrupt here only cuts
		// the session, and the step goes on there (remote's followOutput).
		// Say so once; a second one cuts it.
		select {
		case res = <-done:
		case <-sigs:
			goesOnSays(job.child, "run step", "", remote.SeeHint(targetRef(job.child), "how it ends", "--log")).say(log, report.WarnLevel)
			select {
			case res = <-done:
			case <-sigs:
				cutHolder()
				flush()
				return 130
			}
		}
	}
	silence.Stop()
	flush()
	if res.err != nil {
		log.Fail(res.err)
		partial()
		return 1
	}
	if res.code == 0 && pushFailed != 0 {
		log.Say(report.ErrorLevel, fmt.Sprintf("the copy into @%s had completed and it went on, but the push on @%s failed (%d): check its services", targetRef(job.child), targetRef(job.parent), pushFailed), nil, remote.SeeHint(targetRef(job.parent), "them", "--status"))
		return 1
	}
	var end sessionEnd
	switch {
	case !marked && release:
		end = sessionEnd{"before the copy", "its data there is as it was", []report.Remedy{remote.SeeHint(targetRef(job.child), "whether the release went live", "--releases")}}
	case !marked:
		end = sessionEnd{"before the copy", "its data there is as it was, and " + staysDown, []report.Remedy{remote.SeeHint(targetRef(job.child), "its state", "--status")}}
	case answered:
		end = sessionEnd{"after the copy", "the sync was past its copy there", []report.Remedy{remote.SeeHint(targetRef(job.child), "how it ends", "--log")}}
	default:
		end = sessionEnd{"during the copy", "what the copy wrote decides how the sync ends there", []report.Remedy{remote.SeeHint(targetRef(job.child), "how it ended", "--status")}}
	}
	what := "sync"
	if release {
		what = "release"
	}
	sayEnded(log, job.child, what, res.code, end, end, erred.Load() || taken.Taken(), nil)
	return res.code
}

// sshLost is ssh's exit code when the connection failed or was lost.
const sshLost = 255

// lostSays is what devopsy says of a session that ended with sshLost:
// the connection failed or was lost, or what ssh ran on the server was
// killed outright, which ssh reports the same way (a script that runs
// devopsy as its child says the kill itself: remote's killedLine). when
// places it ("before the switch", or empty); left is what that may have
// left there, true of both, and the caller's details name what shows it. A server's command's
// target has no environment's address, and is named as typed (targetRef).
func lostSays(t *remote.Target, when, left string) string {
	s := "the connection to @" + targetRef(t) + " failed or was lost"
	if when != "" {
		s += " " + when
	}
	return s + ", or its devopsy on the server was killed: " + left
}

// lostRerun says a session cut off (lostSays) that left what left says, with the command to
// run again (command, after the address), which takes up what the cut one left: each step of
// it stands alone.
func lostRerun(t *remote.Target, left, command string) {
	report.Say(report.ErrorLevel, lostSays(t, "", left), nil, report.Fix("", "devopsy @"+targetRef(t)+" "+command))
}

// staysDown is what an operation cut off may leave stopped there, until
// the next lock-taker of the environment starts it (settleStops).
const staysDown = "what it stopped may stay down until the next release, sync, import or snapshot there"

// runPush is the push session: devopsy --sync-push on the parent's
// server, into the child's directory base. Across servers its stdin
// carries the sync key's private half first, and its environment the
// child's host keys as the holder sent them (hostKeys): the parent's
// server reaches the child's with that key alone, never the operator's
// agent. Its session is open on the sync's clock (silence) while it runs. ctx cancelled, it
// ends in order; now cancelled, at once; taken is the interrupts the sync took; erred is set once
// an error of its server's reached the operator.
func runPush(ctx, now context.Context, taken *remote.Interrupts, job *syncJob, base, hostKeys string, rlog *releaseLog, silence *report.Silence, erred *atomic.Bool) int {
	p := job.parent
	env := map[string]string{
		remote.SyncToEnv:         job.to,
		remote.SyncSSHPortEnv:    job.port,
		remote.SyncToBaseEnv:     base,
		remote.SyncIDEnv:         job.id,
		remote.SyncToDirEnv:      base + "/current/.devopsy",
		remote.SyncToProjectEnv:  job.projectName,
		remote.SyncToTargetEnv:   job.child.Address,
		remote.SyncToTypedEnv:    remote.TypedAddress(job.child),
		remote.SyncToHintEnv:     remote.HintAddress(job.child),
		remote.SyncFromTargetEnv: p.Address,
		remote.SyncWatchEnv:      "1",
		images.SyncImagesSumEnv:  images.Sum(job.images),
	}
	if job.reset {
		env[remote.SyncResetEnv] = "1"
	}
	if remote.Color {
		env[remote.ColorEnv] = "1"
	}
	where := "same server"
	if job.sameHost {
		env[remote.SyncToPathEnv] = job.child.Path
	} else {
		env[remote.SyncKeyedEnv] = "1"
		env[remote.SyncHostKeysEnv] = hostKeys
		where = "from " + p.Host + " to " + job.to
	}
	log := report.Default().Tee(rlog.Line)
	log.Info(fmt.Sprintf("copying @%s (%s:%s) into @%s, %s", targetRef(p), p.Host, p.Path, targetRef(job.child), where))
	// The session's stdin stays open until the push ends: the parent's
	// server sees EOF when the session is gone (interrupted, connection
	// lost) and stops copying at once, instead of at its next write.
	r, w, err := os.Pipe()
	if err != nil {
		return 1
	}
	defer r.Close()
	defer w.Close()
	// Cancelled, the session's stdin closes at once, as sshd closes the
	// remote command's when the connection goes: the push sees EOF
	// whether or not the signal to ssh reached it (through a shell that
	// did not exec, it does not).
	stop := context.AfterFunc(ctx, func() { w.Close() })
	defer stop()
	// The key before any beat, so the push reads it whole (takeSyncKey);
	// the pipe holds it until the session starts.
	if !job.sameHost {
		if _, err := w.Write(job.key); err != nil {
			log.Fail(err)
			return 1
		}
	}
	defer heartbeat(w)()
	// Cancelled, the push hears it at its stdin's EOF and ends in order, its words of the
	// interrupt coming back through its ssh, which is ended only if the push has not ended
	// within SSHKillDelay, or at once when now is.
	session, endSession := context.WithCancel(now)
	defer endSession()
	grace := context.AfterFunc(ctx, func() { time.AfterFunc(remote.SSHKillDelay, endSession) })
	defer grace()
	// The push relays the child's rows (childErr): its stream keeps their marks.
	code, err := remote.Call{Target: p, Script: remote.PushScript(p, job.parentName, env), Heartbeat: true, Stdin: r, Log: rlog,
		Relay: remote.RelayName(job.child.Address), ErrorSeen: erred, Steered: true, Interrupted: taken, Silence: silence}.Run(session)
	if err != nil {
		log.Fail(err)
		return 1
	}
	return code
}

// syncWords are the words a release, a rollback, a sync or a reset take after their flag.
type syncWords struct {
	yes    bool
	accept []string
}

// readSyncWords reads args, flag's words: --yes and --accept-image <service>,.... Any other is
// refused by other when it is given (the word and the one after it), else as a word flag does
// not take. code is its exit when it refused one, else -1.
func readSyncWords(t *remote.Target, flag string, args []string, other func(a, next string) cli.UsageError) (w syncWords, code int) {
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		// A rollback never asks: --yes is accepted, for scripts that pass it to every command.
		case a == "--yes" || a == "-y":
			w.yes = true
		case a == "--accept-image":
			// The services whose image the checks let through against their data's history.
			if valueMissing(args, i) {
				return w, usage(t, cli.UsageError{Flag: flag + " --accept-image", Needs: serviceList})
			}
			w.accept = acceptImage(w.accept, args[i+1])
			i++
		default:
			u := cli.UsageError{Flag: flag, Word: a}
			if other != nil {
				next := ""
				if i+1 < len(args) {
					next = args[i+1]
				}
				u = other(a, next)
			}
			return w, usage(t, u)
		}
	}
	return w, -1
}

// runSync implements devopsy @<child> --sync [--yes] [-- <args>...]: the
// parent's data into the child's current release, then its run step.
func runSync(t *remote.Target, projectName string, reset bool, args []string) int {
	flag := "--sync"
	if reset {
		flag = "--reset"
	}
	w, done := readSyncWords(t, flag, args, nil)
	if done >= 0 {
		return done
	}
	yes, accept := w.yes, w.accept
	p := t.ParentTarget
	if t.ParentErr != nil {
		return failErr(t.ParentErr)
	}
	asked := activity.KindSync
	if reset {
		asked = activity.KindReset
	}
	job, err := syncPreflight(t, p, projectName, asked, nil)
	if err != nil {
		return failErr(err)
	}
	if !yes {
		confirm := confirmSync(t, p, "reruns its release's run step there", "nothing synced")
		if reset {
			confirm = typeToGoOn(fmt.Sprintf("this throws away all of @%s's data (%s:%s: every container and volume, all of shared/mnt, data no copy carries included; shared/.env stays) and copies @%s's (%s:%s) into it, then reruns its release's run step there", targetRef(t), t.Host, t.Path, targetRef(p), p.Host, p.Path), nil, envWord(t), "nothing reset", false, yesFix(commandWith(nil), false))
		}
		if err := confirm; err != nil {
			return failErr(err)
		}
	}

	rlog := newReleaseLog("sync", t)
	log := report.Default().Tee(rlog.Line)
	verb := "syncing"
	if reset {
		verb = "resetting from"
	}
	log.Info(fmt.Sprintf("%s @%s into @%s (%s:%s)", verb, targetRef(p), targetRef(t), t.Host, t.Path))
	// The parent's variables first, into the child's pending file: the
	// holder reads its labels from them; on go they move into place.
	cut := cutWords{nothing: "nothing synced", left: "nothing synced"}
	if err := inheritVars(context.Background(), job, rlog, true, cut); err != nil {
		return failInherit(err, cut)
	}
	o := job.sameServer(&remote.SyncOptions{From: p.Address, ID: job.id, Images: job.images, Reset: reset, Again: flag})
	// --accept-image lets the child's images through the check against the
	// parent's data (img sync-check), as it does a release's.
	code := runSyncSession(job, imagesAccept(accept)+remote.HolderScript(t, projectName, o, len(remote.StepArgs(t.Release.Run)) > 0, job.asked), false, rlog)

	// The log goes with the release syncd into, after its own.
	rlog.save(t, "sync", code, "", remote.SyncingInto, true)
	return code
}

// confirmSync asks for the child's environment name before its data is
// replaced, like --destroy; then says what follows the copy. Not at a
// terminal it fails: --yes is the way there.
func confirmSync(t, p *remote.Target, then, nothing string) error {
	where := t.Host + ":" + t.Path
	return typeToGoOn(fmt.Sprintf("this replaces the data of @%s (%s, shared/mnt) with @%s's (%s:%s), then %s", targetRef(t), where, targetRef(p), p.Host, p.Path, then), nil,
		envWord(t), nothing, false, yesFix(commandWith(nil), false))
}

// Server side: the hidden flags a sync runs.
