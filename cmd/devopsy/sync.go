package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/images"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/uids"
)

// A sync, operator side: devopsy @<child> --sync, and the first release
// of a child. See remote/sync.go for the sessions and scripts.

// syncJob is a sync about to run.
type syncJob struct {
	child, parent *remote.Target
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
	// from: the parent is a --from's address, fromAddr as typed, which
	// the child's copy of its server's levels names as such
	// (remote.ParentEnvHeader), resolved anew by later refreshes.
	from     bool
	fromAddr string
	// inherited are the keys the child inherits now that its own shared/.env does not set
	// (remote.Current.Inherited), read for a sync from another environment than its parent,
	// and flag the command that syncs (--sync, --reset, --release-sync, --release): what
	// inheritVars refuses to drop (inheritLost).
	inherited []string
	flag      string
	// read is the source's values as checkInherited read them, which inheritVars takes.
	read *parentVars
	// images are the parent's data's windows (images.Set.ParentData), read
	// in the preflight: the child's side checks and takes them over, the
	// push refuses when they changed since.
	images string
	// inherit is the keys the inherit: of the parent's current release
	// names (remote.ParseInherit), read in the preflight: inheritVars
	// writes them, never what the checkout's names.
	inherit []string
	// key and pub are the sync key's halves (remote.NewSyncKey), across
	// servers: the holder authorizes pub, the push gets key on its stdin.
	key []byte
	pub string
	// parentProjectUser: the parent's user is a project user, which the
	// child's must be too (remote.KindsDiffer).
	parentProjectUser bool
}

// sameServer sets what a child's side copies of a parent on its own
// server (remote.SyncOptions.SameServerFrom): its directory, the child's
// copy's header naming the sync's source, kept alone for a --from; across
// servers the sync key's public half; and the parent's kind either way.
func (job *syncJob) sameServer(o *remote.SyncOptions) *remote.SyncOptions {
	if job.sameHost {
		o.SameServerFrom = job.parent.Path
		o.SameServerHeader = remote.ParentEnvHeader(job.sourceRef(), job.from)
		o.SameServerKeep = job.from
	} else {
		o.Key = job.pub
	}
	o.ParentProjectUser = job.parentProjectUser
	return o
}

// again is flag as the operator ran it, its --from kept, for a refusal's
// fix (remote.SyncOptions.Again).
func (job *syncJob) again(flag string) string {
	if job.from {
		return flag + " --from " + job.fromAddr
	}
	return flag
}

// fromOther says whether the sync is from another environment than the child's parent. A
// parent that resolves is told by its server (ssh -G's user, host and port, or the one
// machine the preflight's probe found the source on, job.sameHost, beside the child's) and
// its path; one that does not resolve for want of a server by its environment at the child's
// instance, on whatever server the --from names.
func (job *syncJob) fromOther() bool {
	if !job.from {
		return false
	}
	c, p := job.child, job.parent
	pt := c.ParentTarget
	if c.ParentErr != nil || pt == nil {
		return p.Name != c.Parent || p.Instance != c.Instance
	}
	if p.Path != pt.Path {
		return true
	}
	return !sameHost(p.Host, pt.Host) && !(job.sameHost && sameHost(pt.Host, c.Host))
}

// source names the environment a sync copies from in what its preflight refuses: "the
// parent", or "the source" for a --from another environment.
func (job *syncJob) source() string {
	if job.fromOther() {
		return "the source"
	}
	return "the parent"
}

// inheritFrom is what the refusal of a sync from another environment than the child's
// parent says (remote.InheritFrom), the sync flag's (--sync, --reset, --release-sync,
// --release); nil for the parent's sync.
func (job *syncJob) inheritFrom() *remote.InheritFrom {
	if !job.fromOther() {
		return nil
	}
	c := job.child
	w := &remote.InheritFrom{From: targetRef(job.parent), Name: job.parent.Name, Hint: remote.HintAddress(job.parent),
		Again: "devopsy @" + remote.HintAddress(c) + " " + job.again(job.flag)}
	if c.ParentErr == nil && c.ParentTarget != nil {
		w.Parent = "devopsy @" + remote.HintAddress(c) + " " + job.flag
	}
	return w
}

// inheritLost is the refusal of a sync from another environment than the child's parent
// that gives less than the child inherits now (job.inherited, the child's check's,
// remote.Current.Inherited): a key the source's inherit: does not name, or one it has no
// value for (once its values are read, job.read), a key both when it is both. nil when
// nothing is lost.
func (job *syncJob) inheritLost() error {
	w := job.inheritFrom()
	if w == nil {
		return nil
	}
	var unnamed, unset []string
	for _, k := range job.inherited {
		if !slices.Contains(job.inherit, k) {
			unnamed = append(unnamed, k)
		}
		if job.read != nil {
			if _, ok := nearestValue(job.read.levels, k); !ok {
				unset = append(unset, k)
			}
		}
	}
	if len(unnamed)+len(unset) == 0 {
		return nil
	}
	return w.InheritLoss(job.child, unnamed, unset)
}

// nearestValue is key k's value in a source's levels (readParent's), nearest first, as the
// child's inherit.env takes it.
func nearestValue(levels map[string]map[string]string, k string) (string, bool) {
	for _, l := range []string{"shared", "inherit", "instance", "project", "parent"} {
		if v, ok := levels[l][k]; ok {
			return v, true
		}
	}
	return "", false
}

// checkInherited refuses, before the question and anything a release runs first, a sync from
// another environment than the child's parent that would drop a key the child inherits: its
// source's values read (a session of its own, kept on the job for inheritVars), a key the
// source's inherit: does not name or has no value for.
func (job *syncJob) checkInherited(ctx context.Context) error {
	if job.inheritFrom() == nil || len(job.inherited) == 0 {
		return nil
	}
	read, err := readParent(ctx, job.parent, true)
	if err != nil {
		return err
	}
	job.read = &read
	return job.inheritLost()
}

// sourceRef is what the child's copy names as its source: a --from's
// address as typed, else the parent's.
func (job *syncJob) sourceRef() string {
	if job.from {
		return job.fromAddr
	}
	return job.parent.Address
}

// staleInherit is the age past which another sync's pending inherited
// variables are a leftover: longer than any wait for the release lock.
const staleInherit = time.Hour

// newSyncID is a sync's id: the time, then random hex, so two syncs never
// share one, from one operator or two.
func newSyncID() string {
	return fmt.Sprintf("%d.%06x", time.Now().Unix(), rand.IntN(1<<24))
}

// syncPreflight checks a sync of p into c can start, before anything
// changes: c is a child with a run step, p another environment of the same
// project, released; across servers, a child the parent's server can
// reach, and the sync's key pair; with the child's facts (a release's
// check), both sides of one kind and the child's host keys there.
func syncPreflight(c, p *remote.Target, projectName string, reset bool, from string, child *remote.Current) (*syncJob, error) {
	if c.Parent == "" {
		return nil, fmt.Errorf("@%s is not a child: environment %s has no parent: in %s", targetRef(c), c.Name, cmp.Or(c.File, "the project's config"))
	}
	if p == nil {
		return nil, fmt.Errorf("environment %s: its parent %s is not resolved", c.Name, c.Parent)
	}
	if p.Project == nil || c.Project == nil || p.Project.Name != c.Project.Name {
		return nil, fmt.Errorf("@%s is not an environment of %s: a sync copies between environments of one project", targetRef(p), c.Project.Name)
	}
	if c.Release == nil || len(remote.StepArgs(c.Release.Run)) == 0 {
		return nil, errors.New(missingSteps(c, "release"))
	}
	job := &syncJob{child: c, parent: p, projectName: projectName, parentName: p.ComposeName(), id: newSyncID(), reset: reset, from: from != "", fromAddr: from}
	job.sameHost = sameHost(c.Host, p.Host)
	// Addresses that resolve apart may still be one machine: a marker the parent's check
	// writes says so, once read back through the child's address (sameMachine).
	probe := !job.sameHost && oneUser(c.Host, p.Host)
	if p.Address == c.Address {
		return nil, fmt.Errorf("@%s and its parent are the same environment (%s:%s)", targetRef(c), p.Host, p.Path)
	}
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
	check := remote.ParentCheckScript(p, job.parentName, needs)
	if probe {
		check += remote.SameMachineMark(job.id)
	}
	code, err := remote.SSH(p, check, bytes.NewReader(nil), &out, false)
	if err != nil {
		return nil, err
	}
	if code != 0 {
		// The check said why.
		// Named by its address alone: whether it is the parent takes the probe, which reads the
		// check's output.
		return nil, saidAbove{fmt.Sprintf("could not check @%s (%d)", targetRef(p), code)}
	}
	if probe && sameMachine(c, job.id, remote.ParseSameMark(out.String())) {
		job.sameHost = true
		job.to, job.port, job.key, job.pub = "", "", nil, ""
	}
	if job.sameHost && p.Path == c.Path {
		return nil, fmt.Errorf("@%s and its parent are the same environment (%s:%s)", targetRef(c), p.Host, p.Path)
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
		return nil, &report.Failure{Msg: fmt.Sprintf("%s @%s (%s:%s) has no current release", job.source(), targetRef(p), p.Host, p.Path), Remedies: []report.Remedy{report.Fix("release it first:", "devopsy @"+remote.HintAddress(p)+" --release")}}
	case cur.Importing:
		return nil, &report.Failure{Msg: fmt.Sprintf("an import into %s @%s (%s:%s) is running: sync once it is done", job.source(), targetRef(p), p.Host, p.Path), Remedies: []report.Remedy{remote.SeeHint(targetRef(p), "it", "--status")}}
	case cur.Mark.IsImport():
		return nil, &report.Failure{Msg: fmt.Sprintf("the import of %s into %s @%s (%s:%s) did not complete: complete it, then sync", cur.Mark.From, job.source(), targetRef(p), p.Host, p.Path), Remedies: remote.ImportFixes(remote.HintAddress(p), cur.Mark.From, p.Parent != "")}
	case cur.Mark.IsRestore():
		return nil, &report.Failure{Msg: fmt.Sprintf("the restore of snapshot %s into %s @%s (%s:%s) did not complete: complete it, then sync", cur.Mark.From, job.source(), targetRef(p), p.Host, p.Path), Remedies: remote.RestoreFixes(remote.HintAddress(p), cur.Mark.From, p.Parent != "")}
	case cur.Mark != nil:
		return nil, &report.Failure{Msg: fmt.Sprintf("%s @%s (%s:%s) holds data from a sync that did not complete", job.source(), targetRef(p), p.Host, p.Path), Remedies: []report.Remedy{report.Fix("sync it first:", "devopsy @"+remote.HintAddress(p)+" --sync")}}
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
	if code, err := remote.SSH(c, remote.SameMachineProbe(id), bytes.NewReader(nil), &out, false); err != nil || code != 0 {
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
func runSyncSession(job *syncJob, script string, release bool, rlog *releaseLog, color bool) int {
	log := report.Default().Tee(rlog.Line)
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
	// The marker is taken out of stderr (holders print on one stream)
	// before the lines are colored for the terminal: the holder's
	// streams are read here, not in SSHContext.
	// The child's and the parent's sessions mark their rows alike wide.
	remote.MarkApart(job.child, job.parent)
	shown := remote.Show(job.child)
	out, errOut := shown.Out, shown.Err
	// The marker comes on stderr: holders print on one stream.
	marker := make(chan string, 1)
	lm := &remote.LineMarker{Prefix: remote.SyncMarker, Found: func(rest string) { marker <- rest }}
	mwErr := lm.Writer(errOut)
	flush := func() {
		mwErr.Flush()
		shown.Flush()
	}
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
	go func() {
		code, err := remote.SSHStreams(remote.WithBeat(remote.WithoutInterrupt(holderCtx), w), job.child, nil, remote.HeartbeatLine()+script, r, out, mwErr, false, rlog)
		done <- result{code, err}
	}()
	// Interrupted before the marker, devopsy answers abort at once and
	// closes the holder's stdin, then waits for it, as for a release:
	// waiting for the lock, its watcher ends it; past it, it reads the
	// abort after its prepare and restores in this session; a release
	// before its switch is cancelled by its watcher. A second interrupt
	// ends the session. After the marker, the push ends first, so
	// nothing copies into the child once its services are back, then
	// the holder gets abort.
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigs)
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
		_, _ = w.WriteString("abort\n")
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
				endHolder()
				<-done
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
			log.Error("the session on @" + targetRef(job.child) + " named another sync than this one, " + strconv.Quote(id) + ": nothing copied, aborting the sync")
			stopBeat()
			_, _ = w.WriteString("abort\n")
			w.Close()
			select {
			case <-done:
			case <-sigs:
				endHolder()
				<-done
			}
			flush()
			return 1
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		pushed := make(chan int, 1)
		go func() { pushed <- runPush(ctx, job, base, hostKeys, rlog, color) }()
		var code int
		interrupted := false
		select {
		case code = <-pushed:
		case <-sigs:
			interrupted = true
			log.Error("interrupted: stopping the copy from @" + targetRef(job.parent) + ", then aborting the sync")
			cancel()
			<-pushed
		case res = <-done:
			// The holder is gone (its server's connection dropped, its
			// session killed): it decided on its way out (or whatever
			// takes the child's lock next does), so nothing may copy
			// into the child any more, and nobody is left to answer.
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
			answer = "abort\n"
		} else if code == sshLost {
			// The push's session is gone, not necessarily the push: what
			// the copy wrote decides, never the answer.
			answer = "abort\n"
			log.Say(report.ErrorLevel, lostSays(job.parent, "during the copy", "what the copy wrote decides how the sync ends on @"+targetRef(job.child)), nil, remote.SeeHint(targetRef(job.child), "how it ended", "--status"))
		} else if code == remote.PushRefusedExit {
			answer = remote.PushRefused + "\n"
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
				flush()
				return 130
			}
		}
	}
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
	if res.code == sshLost {
		switch {
		case !marked && release:
			log.Say(report.ErrorLevel, lostSays(job.child, "before the copy", "its data there is as it was"), nil, remote.SeeHint(targetRef(job.child), "whether the release went live", "--releases"))
		case !marked:
			log.Say(report.ErrorLevel, lostSays(job.child, "before the copy", "its data there is as it was, and "+staysDown), nil, remote.SeeHint(targetRef(job.child), "its state", "--status"))
		case answered:
			log.Say(report.ErrorLevel, lostSays(job.child, "after the copy", "the sync was past its copy there"), nil, remote.SeeHint(targetRef(job.child), "how it ends", "--log"))
		default:
			log.Say(report.ErrorLevel, lostSays(job.child, "during the copy", "what the copy wrote decides how the sync ends there"), nil, remote.SeeHint(targetRef(job.child), "how it ended", "--status"))
		}
	}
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
// agent.
func runPush(ctx context.Context, job *syncJob, base, hostKeys string, rlog *releaseLog, color bool) int {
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
		remote.HeartbeatEnv:      fmt.Sprint(int(remote.HeartbeatEvery().Seconds())),
		images.SyncImagesSumEnv:  images.Sum(job.images),
	}
	if job.reset {
		env[remote.SyncResetEnv] = "1"
	}
	if color {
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
	// The push relays the child's rows (childErr): its stream keeps their marks.
	pushCtx := remote.WithRelay(remote.WithoutInterrupt(ctx), remote.RelayName(job.child.Address))
	code, err := remote.SSHContext(pushCtx, p, nil, remote.PushScript(p, job.parentName, env), r, nil, false, rlog)
	if err != nil {
		log.Fail(err)
		return 1
	}
	return code
}

// inheritVars writes what a child gets from its parent's server, from
// one read of its files (parentLevels): the keys the parent's current
// release's inherit: names (job.inherit, never the checkout's: a checkout
// could otherwise take any of the parent's variables into a child), each
// from the nearest of its shared/.env, its inherit.env (what it inherited
// itself, down a chain), its instance's and project's .env and its
// parent.env, as the child's shared/inherit.env: the whole file, so a
// resync replaces it. With pending (a re-sync), into the child's
// remote.SyncInheritPending instead, before the holder prepares: the sync
// reads its labels and everything else from it, and moves it into place
// on go, so a failed copy changes nothing. The child's own shared/.env
// wins over it, and a key set there too is named. A key the parent does
// not set is reported, never written. With copy (a sync's: from its own
// source), also the child's copy of the parent's instance and project
// levels (writeParentEnv), when the parent is on another server. Values travel over SSH's stdin, and only names
// are printed.
func inheritVars(ctx context.Context, job *syncJob, rlog *releaseLog, color bool, pending, copy bool) error {
	c, p := job.child, job.parent
	// On one server the child copies its parent's parent.env itself
	// (SyncOptions.SameServerFrom).
	copy = copy && !job.sameHost
	if len(job.inherit) == 0 && !copy {
		return nil
	}
	log := report.Default().Tee(rlog.Line)
	var read parentVars
	if job.read != nil {
		// The check's read (checkInherited), one session for both.
		read = *job.read
	} else {
		var err error
		if read, err = readParent(ctx, p, len(job.inherit) > 0); err != nil {
			return err
		}
	}
	files := read.levels
	// The inherited variables pending on a re-sync (a first release's are
	// kept whatever happens: the next release is a first one again); the
	// copy pending on every sync, so one that aborts leaves the child's
	// copy, and the source it names, as they were.
	pendingID := ""
	if pending {
		pendingID = job.id
	}
	if len(job.inherit) == 0 {
		if copy {
			return writeParentEnv(ctx, c, p, job.sourceRef(), read, job.from, job.id, log)
		}
		return nil
	}

	// Nearest first, as the parent's devopsy read them (its values).
	var lines strings.Builder
	var keys, missing []string
	for _, k := range job.inherit {
		if v, ok := nearestValue(files, k); ok {
			lines.WriteString(cli.DotenvLine(k, v) + "\n")
			keys = append(keys, k)
		} else {
			missing = append(missing, k)
		}
	}
	// With the copy, both in one session.
	var copied, left []string
	if copy {
		var content string
		var err error
		if content, copied, left, err = copyContent(job.sourceRef(), read, job.from); err != nil {
			return err
		}
		lines.WriteString(remote.ParentVarsSeparator + "\n" + content)
	}
	var res bytes.Buffer
	// Gated: the variables go once the child holds its release lock.
	code, err := remote.SSHContext(remote.WithGate(ctx), c, nil, remote.ParentVarsWriteScript(c, keys, pendingID, job.id, true, copy), strings.NewReader(remote.GatedInput(lines.String())), &res, false, nil)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("could not write @%s's inherited variables (%d)", targetRef(c), code)
	}
	shadowed, before := remote.ParseParentVarsWritten(res.String())
	if copy {
		saidCopied(c, p, copied, before, log)
		toolVarsLeft(c, p, left, log)
	}
	switch {
	case len(keys) > 0 && pending:
		log.Info(fmt.Sprintf("inherited %s from @%s for @%s's sync (its shared/%s once the copy is in)", strings.Join(keys, ", "), targetRef(p), targetRef(c), remote.InheritFile))
	case len(keys) > 0:
		log.Info(fmt.Sprintf("inherited %s from @%s into @%s's shared/%s", strings.Join(keys, ", "), targetRef(p), targetRef(c), remote.InheritFile))
	}
	if len(shadowed) > 0 {
		log.Say(report.WarnLevel, fmt.Sprintf("@%s's own shared .env also sets %s, which wins there", targetRef(c), strings.Join(shadowed, ", ")), nil, report.Hint("to inherit it:", "devopsy @"+targetRef(c)+" --vars unset "+strings.Join(shadowed, " ")))
	}
	if len(missing) > 0 {
		// Info: a parent leaves a key of its inherit: unset on purpose (a login open on prod).
		log.Info(fmt.Sprintf("not inherited, @%s sets none of them: %s (its current release's inherit:)", targetRef(p), strings.Join(missing, ", ")))
	}
	return nil
}

// runInherit implements devopsy @<child> --inherit: the parent's inherited
// variables into the child, nothing copied, no run step.
func runInherit(t *remote.Target, projectDir string, projectEnv func(string) (string, bool), projectName string, args []string, color bool) int {
	if len(args) > 0 {
		return usage(t, cli.UsageError{Flag: "--inherit", Word: args[0]})
	}
	if t.Parent == "" {
		return fail(fmt.Sprintf("@%s is not a child: no parent: in its config", targetRef(t)))
	}
	if t.ParentErr != nil {
		return failErr(t.ParentErr)
	}
	p := t.ParentTarget
	job := &syncJob{child: t, parent: p, projectName: projectName, parentName: p.ComposeName()}
	var parentEnv string
	for _, x := range []*remote.Target{p, t} {
		var out bytes.Buffer
		script := remote.CurrentExistsScript(x, nil)
		if x == p {
			script = remote.ParentInheritScript(p)
		}
		code, err := remote.SSH(x, script, bytes.NewReader(nil), &out, false)
		if err != nil {
			return fail(err.Error())
		}
		if code != 0 {
			return fail(fmt.Sprintf("could not check @%s (%d)", targetRef(x), code))
		}
		if !remote.ParseCurrent(out.String()).Current {
			return fail(fmt.Sprintf("@%s (%s:%s) has no current release: release it first", targetRef(x), x.Host, x.Path))
		}
		if x == p {
			job.inherit = remote.ParseInherit(out.String())
		} else {
			parentEnv = remote.ParseCurrent(out.String()).ParentEnv
		}
	}
	rlog := newReleaseLog("inherit", t)
	// The copy of the parent's server's levels, from where the last sync
	// copied it, whatever inherit: says.
	refreshParentEnv(context.Background(), t, projectDir, projectEnv, &parentEnv, report.Default().Tee(rlog.Line))
	if len(job.inherit) == 0 {
		// Nothing inherited now: what was goes, as a sync naming keys
		// replaces the file.
		code, err := remote.SSHContext(remote.WithGate(context.Background()), t, nil, remote.InheritWriteScript(t, nil, ""), strings.NewReader(remote.GatedInput("")), io.Discard, false, nil)
		if err != nil || code != 0 {
			return fail(fmt.Sprintf("could not empty @%s's shared/%s (%v, %d)", targetRef(t), remote.InheritFile, err, code))
		}
		report.Warn(fmt.Sprintf("@%s inherits nothing: no inherit: on %s in @%s's current release, so its shared/%s is empty now", targetRef(t), p.Name, targetRef(p), remote.InheritFile))
		return 0
	}
	if err := inheritVars(context.Background(), job, rlog, color, false, false); err != nil {
		return fail("inherit: " + err.Error())
	}
	// What applies them, as --vars set says it.
	var out bytes.Buffer
	if code, err := remote.SSH(t, remote.VarsHintScript(t), bytes.NewReader(nil), &out, false); err == nil && code == 0 {
		_, applied := remote.ParseVarsApplied(out.String())
		sayApplied(t, nil, "inherited into "+varsScope(t, nil), cli.Edit{File: ".env"}, applied)
	}
	return 0
}

// syncWords are the words a release, a rollback, a sync or a reset take after their flag.
type syncWords struct {
	yes    bool
	accept []string
	// fromGiven says --from was typed, from its address without the @, fromT it loaded
	// (loadFrom).
	fromGiven bool
	from      string
	fromT     *remote.Target
}

// readSyncWords reads args, flag's words: --yes, --accept-image <service>,..., and --from
// <address> where withFrom. Any other is refused by other when it is given (the word and the one
// after it), else as a word flag does not take. code is its exit when it refused one, else -1.
func readSyncWords(t *remote.Target, flag string, args []string, withFrom bool, other func(a, next string) cli.UsageError) (w syncWords, code int) {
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
		case withFrom && a == "--from":
			// Where a sync copies from, instead of the parent: an address, its @ optional.
			if valueMissing(args, i) {
				return w, usage(t, cli.UsageError{Flag: flag + " --from", Needs: "@<target>"})
			}
			w.fromGiven, w.from = true, strings.TrimPrefix(args[i+1], "@")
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

// loadFrom loads --from's address once all the words are read, so a word after it is still a
// usage error: one none by its grammar, an empty one included, is a usage error (typedTarget),
// one naming nothing configured a failure. Its exit when it failed, else -1.
func (w *syncWords) loadFrom(t *remote.Target, projectDir string, projectEnv func(string) (string, bool)) int {
	if !w.fromGiven {
		return -1
	}
	var err error
	if w.fromT, err = typedTarget(remote.LoadTarget, projectDir, w.from, projectEnv); err != nil {
		return failErr(fmt.Errorf("--from: %w", err))
	}
	return -1
}

// runSync implements devopsy @<child> --sync [--from @<address>] [--yes]
// [-- args...]: the parent's data into the child's current release, then
// its run step.
func runSync(t *remote.Target, projectDir string, projectEnv func(string) (string, bool), projectName string, reset bool, args []string, color bool) int {
	flag := "--sync"
	if reset {
		flag = "--reset"
	}
	w, done := readSyncWords(t, flag, args, true, nil)
	if done >= 0 {
		return done
	}
	if done := w.loadFrom(t, projectDir, projectEnv); done >= 0 {
		return done
	}
	yes, from, fromT, accept := w.yes, w.from, w.fromT, w.accept
	p := t.ParentTarget
	if fromT == nil && t.ParentErr != nil {
		return failErr(t.ParentErr, report.Fix("sync from an address instead:", "devopsy @"+targetRef(t)+" "+flag+" --from "+parentGuess(t)))
	}
	if fromT != nil {
		p = fromT
	}
	job, err := syncPreflight(t, p, projectName, reset, from, nil)
	if err != nil {
		return failErr(err)
	}
	job.flag = flag
	if job.fromOther() {
		// What the child inherits now, which a sync from another environment may drop.
		var out bytes.Buffer
		if code, err := remote.SSH(t, remote.CurrentExistsScript(t, nil), bytes.NewReader(nil), &out, false); err != nil || code != 0 {
			return failErr(cmp.Or(err, fmt.Errorf("could not check @%s (%d)", targetRef(t), code)))
		}
		job.inherited = remote.ParseCurrent(out.String()).Inherited
		if err := job.checkInherited(context.Background()); err != nil {
			return failErr(err)
		}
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
	if err := inheritVars(context.Background(), job, rlog, color, true, true); err != nil {
		log.Fail(fmt.Errorf("inherit: %w: nothing synced", err))
		return 1
	}
	o := job.sameServer(&remote.SyncOptions{From: p.Address, Inherit: len(job.inherit) > 0, ID: job.id, Images: job.images, Reset: reset, NoInherit: len(job.inherit) == 0, Again: job.again(flag), FromOther: job.inheritFrom()})
	// --accept-image lets the child's images through the check against the
	// parent's data (img sync-check), as it does a release's.
	code := runSyncSession(job, imagesAccept(accept)+remote.HolderScript(t, projectName, o, len(remote.StepArgs(t.Release.Run)) > 0), false, rlog, color)

	// The log goes with the release syncd into, after its own.
	rlog.Line(report.Line(report.InfoLevel, fmt.Sprintf("sync exited %d", code)))
	text := rlog.Text()
	if m := remote.SyncingInto.FindSubmatch(text); m != nil {
		text = append([]byte("\n"), text...)
		if c, err := remote.SSHWith(t, nil, remote.LogSaveScript(t, string(m[1]), true), bytes.NewReader(text), io.Discard, false, nil); err != nil || c != 0 {
			report.Warn(fmt.Sprintf("could not save the sync log on the server (%v, %d)", err, c))
		}
	}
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

// errOut is stderr for what syncs, --export and --import run: never an
// *os.File, so commands write to a pipe devopsy drains and never die of a
// broken pipe when the session that called devopsy is gone (they would
// leave services stopped).
var errOut = &quietWriter{w: os.Stderr}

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
type quietWriter struct {
	w     io.Writer
	mu    sync.Mutex
	file  *os.File
	relay *report.Relay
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

// interruptible cancels its context on SIGINT, SIGTERM, SIGHUP and
// SIGPIPE (the session gone), so a sync stops copying and restores its
// services instead of dying.
func interruptible() (context.Context, func()) {
	ctx, cancel := context.WithCancel(context.Background())
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGPIPE)
	go func() {
		select {
		case <-sigs:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, func() { signal.Stop(sigs); cancel() }
}

// errInterrupted is the error of a step its signal ended (a cancel, the
// watcher's SIGTERM, the session gone).
var errInterrupted = errors.New("interrupted")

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

// docker runs docker args, its output to errOut.
func docker(ctx context.Context, args ...string) error {
	trace(append([]string{"docker"}, args...))
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stdout, cmd.Stderr = errOut, errOut
	return cmd.Run()
}

// dockerOut runs docker args and returns its output.
func dockerOut(ctx context.Context, args ...string) (string, error) {
	trace(append([]string{"docker"}, args...))
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stderr = errOut
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

// ensureUtilImage gets devopsy's util image ready on this host: built
// when missing, which fails what needs it when the build does; rebuilt,
// its base pulled and nothing cached, once older than
// remote.UtilImageMaxAge, so what runs as root on the data gets alpine's
// fixes. A rebuild that fails only warns: the image there still works,
// and a registry out of reach must not stop a sync, an import or
// --destroy; the next use tries again. Two at once on a host are
// harmless: a build tags the image only once complete, and the image a
// rebuild replaced is removed without -f, so one a container still runs
// stays.
func ensureUtilImage(ctx context.Context) error { return ensureUtilImageWith(ctx, "docker") }

// ensureUtilImageWith is ensureUtilImage through the docker given: the door's own, for
// its grants.
func ensureUtilImageWith(ctx context.Context, docker string) error {
	return ensureUtilImageSaying(ctx, "building "+remote.UtilImage, docker)
}

// ensureUtilImageSaying is ensureUtilImageWith saying building, before a build, as its caller
// words why it needs the image where nothing else said so (the setup's plan).
func ensureUtilImageSaying(ctx context.Context, building, docker string) error {
	out, err := exec.CommandContext(ctx, docker, "image", "inspect", "-f", "{{.Id}} {{.Created}}", remote.UtilImage).Output()
	if err != nil {
		report.Info(building)
		if err := buildUtilImage(ctx, false, docker); err != nil {
			return fmt.Errorf("building %s: %w", remote.UtilImage, err)
		}
		return nil
	}
	id, created, _ := strings.Cut(strings.TrimSpace(string(out)), " ")
	// A date Docker writes otherwise counts as old: a rebuild too many
	// costs a minute, never a stale image.
	if t, err := time.Parse(time.RFC3339Nano, created); err == nil && time.Since(t) < remote.UtilImageMaxAge {
		return nil
	}
	report.Info("updating " + remote.UtilImage + ", built over a week ago")
	if err := buildUtilImage(ctx, true, docker); err != nil {
		if ctx.Err() != nil {
			return interrupted(ctx, err)
		}
		report.Warn("updating "+remote.UtilImage+" failed: going on with the one there", err.Error())
		return nil
	}
	now, err := exec.CommandContext(ctx, docker, "image", "inspect", "-f", "{{.Id}}", remote.UtilImage).Output()
	if now := strings.TrimSpace(string(now)); err == nil && id != "" && now != "" && now != id {
		// Untagged now; a container still running it keeps it.
		_ = exec.CommandContext(ctx, docker, "image", "rm", id).Run()
	}
	return nil
}

// buildUtilImage builds remote.UtilImage from its Dockerfile, refresh as
// remote.BuildUtilImageArgs says. The Dockerfile goes in from a file,
// never a pipe: a docker that exits before reading it (its daemon down)
// would raise SIGPIPE, which interruptible takes for the operator's
// interrupt, cancelling the whole command.
func buildUtilImage(ctx context.Context, refresh bool, docker string) error {
	f, err := os.CreateTemp("", "devopsy-util-*.Dockerfile")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if _, err := f.WriteString(strings.Join(remote.UtilDockerfile, "\n") + "\n"); err != nil {
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, docker, remote.BuildUtilImageArgs(refresh)...)
	cmd.Stdin = f
	cmd.Stdout, cmd.Stderr = io.Discard, errOut // stdout: the image's id
	return cmd.Run()
}

// runUtilImage is the hidden remote.UtilImageFlag: ensureUtilImage, for
// a script about to use the image.
func runUtilImage() int {
	if err := ensureUtilImage(context.Background()); err != nil {
		return failErr(err)
	}
	return 0
}

// syncEnv reads the sync's variables in a push: the child's directory and
// project are required.
func syncEnv(flag string) (toDir, toProject string, err error) {
	toDir, toProject = os.Getenv(remote.SyncToDirEnv), os.Getenv(remote.SyncToProjectEnv)
	if toDir == "" || toProject == "" {
		return "", "", &report.Failure{Msg: flag + " only runs in a sync's push, on the parent's server", Remedies: []report.Remedy{report.Hint("a sync runs it (--sync on the child)")}}
	}
	return toDir, toProject, nil
}

// runSyncPush implements the hidden --sync-push, on the parent's server
// in its current release: the data capability's prepare parent, then the
// parent side's set stopped (cli.DataStops), the entries of mnt its mnt
// services bind-mount rsynced, each custom service exported into a spool
// in the child's directory and imported there, the stopped services
// started again, and finish parent go|abort.
func runSyncPush(cwd string, args []string, color bool) int {
	if _, _, err := syncEnv(cli.SyncPushFlag); err != nil {
		return fail(err.Error())
	}
	keyed := false
	for _, a := range args {
		switch a {
		case "reset":
			// The child's first write wipes it first: this side's own, and
			// the child's devopsy's (its imports) through --sync-exec.
			os.Setenv(remote.SyncResetEnv, "1")
		case "key":
			keyed = true
		default:
			return usage(nil, cli.UsageError{Flag: cli.SyncPushFlag, Word: a, Usage: cli.SyncPushFlag + " [reset] [key]"})
		}
	}
	reset := os.Getenv(remote.SyncResetEnv) != ""
	projectDir, err := cli.FindProjectDir(cwd)
	if err != nil {
		return fail(err.Error())
	}
	base, project := filepath.Dir(cwd), composeName(cwd)
	// Across servers, the sync's key first on stdin, before the session's
	// beats: its sessions to the child go with it alone.
	if keyed {
		done, err := takeSyncKey(base)
		if err != nil {
			return fail("the sync's key: " + err.Error())
		}
		defer done()
	}
	ctx, stop := interruptible()
	defer stop()
	if os.Getenv(remote.SyncWatchEnv) != "" {
		ctx = watchSession(ctx)
	}
	// Cancelled before the end (a signal, the session's EOF): nobody
	// reads this session any more, so the rest goes to the log too. cwd
	// is $base/current, as the push script's cd left it.
	ctx, kept := keptOnCut(ctx, base)
	defer kept()

	in, code := pushChecks(ctx, cwd, projectDir, reset)
	if in == nil {
		if code == 1 {
			// Refused before writing anything, said: the sync's other ends say no more of it.
			return remote.PushRefusedExit
		}
		return code
	}
	services, streams, dirs, vols, child, childUIDs := in.services, in.streams, in.dirs, in.vols, in.child, in.childUIDs

	set := cli.DataStops(services, cli.SyncParent, "")
	// What it stopped comes back: restoring reads the containers' state.
	restoreParent := func() error {
		return restoreServices(cwd, services, restoreOpts{fallback: cli.StoppedNames(set)})
	}
	env := dataHookEnv(services, cli.StoppedNames(set))
	// finish parent runs whatever happened, after the services are back,
	// and never with the sync's context: it restores too. Its word is the
	// copy's, as the child's: go once the copy completed, even when a
	// service here did not come back (that fails the command, said).
	finish := func(code int, copied bool) int {
		answer := "go"
		if !copied {
			answer = "abort"
		}
		if err := runDataHook(context.Background(), cwd, projectDir, env, nil, nil, nil, "finish", "parent", answer); err != nil {
			code = fail("the data capability's finish parent " + answer + ": " + err.Error())
		}
		return code
	}
	// What a take killed outright left stopped here starts first, as for
	// an export (PushScript holds the release lock, shared, so no take's
	// stopped pass runs): the push's restore removes the record whole, its
	// snapshot lines with it (review of 2026-10-25, round 3).
	if err := settleStops(cwd, base); err != nil {
		return finish(fail(err.Error()), false)
	}
	if err := runDataHook(ctx, cwd, projectDir, env, nil, nil, nil, "prepare", "parent"); err != nil {
		return finish(fail("the data capability's prepare parent: "+err.Error()), false)
	}
	// On the same server, a child that decided already (its gate closed)
	// is seen before anything stops here: the claim would refuse later.
	if os.Getenv(remote.SyncToEnv) == "" {
		if toBase := os.Getenv(remote.SyncToBaseEnv); !fileExists(filepath.Join(toBase, remote.SyncOpenFile(os.Getenv(remote.SyncIDEnv)))) && !fileExists(filepath.Join(toBase, remote.SyncStartedFile)) {
			return finish(fail("the child's side ended already ("+toBase+"): nothing copied"), false)
		}
	}
	// The parent starts again on its own data what it stops: refused
	// before anything stops when that start would be (gateBeforeStop:
	// nothing when none of the set runs, as for a take and an export).
	if err := gateBeforeStop(cwd, cwd, set); err != nil {
		return finish(fail("the parent: "+err.Error()), false)
	}
	// What an earlier push or export left (its devopsy killed outright):
	// this push holds the sync lock, so nothing else is using it.
	if err := removeLeftoverClones(project, base); err != nil {
		return finish(fail(err.Error()), false)
	}
	var src dataSet
	if len(dirs)+len(vols) > 0 {
		if src, err = syncData(ctx, projectDir, dirs, vols); err != nil {
			return finish(fail(err.Error()), false)
		}
		if err := kindMismatch(src, child, reset, os.Getenv(remote.SyncToEnv) != ""); err != nil {
			return finish(fail(err.Error()), false)
		}
	}
	// Where the data clones by reflinks, the services stopped for its
	// copy are down for the clone only: the copy is made from the clone,
	// they run again meanwhile. Only a stop the labels ask for of what the
	// rsync copies: with none of it stopped (a database dumped, storage
	// under a running app), the copy reads the live data as before. The
	// check before anything stops: only the clone is downtime.
	copiesStopped := func(names []string) bool {
		return slices.ContainsFunc(services, func(s cli.SyncService) bool {
			return s.HasData && s.Copy == cli.CopyVolumes && slices.Contains(names, s.Name)
		})
	}
	id := os.Getenv(remote.SyncIDEnv)
	checked := filepath.Join(base, remote.SyncClonePrefix+id)
	canClone := copiesStopped(cli.StoppedNames(set)) && cloneCheck(ctx, project, base, id, src)
	if ctx.Err() != nil {
		// Cancelled during the check: nothing stopped, nothing copied.
		_ = os.Remove(checked)
		return finish(fail("interrupted: nothing copied"), false)
	}
	stopped, err := stopServices(cwd, set)
	if err != nil {
		_ = os.Remove(checked)
		// What it stopped before failing comes back: restoring reads the
		// containers' state, not what stopping did.
		code := fail(err.Error())
		if err := restoreParent(); err != nil {
			fail(err.Error())
		}
		return finish(code, false)
	}
	from, cloned := src, false
	if canClone && copiesStopped(stopped) {
		var clone string
		if clone, cloned = syncClone(ctx, project, base, id, src); cloned {
			from = src.in(clone)
			defer func() {
				if err := removeClone(context.Background(), cloneContainer(project, id).with("-unclone"), base, filepath.Base(clone)); err != nil {
					report.Warn("removing the sync's clone: " + err.Error())
				}
			}()
		}
	}
	if !cloned {
		_ = os.Remove(checked)
	}
	// The child's side writes remote.SyncStartedFile before its first
	// change and SyncDoneFile after the last (the rsync's or the last
	// import's): what its holder decides from, answer or not.
	copyFiles := func(last bool) {
		if code == 0 && len(dirs)+len(vols) > 0 {
			if ctx.Err() != nil {
				// Before the rsync's claim: none of its files written.
				code = fail("interrupted: the files not copied")
				return
			}
			if err := syncRsync(ctx, from, project, childOwners(child), childShares(child), childUIDs, last); err != nil {
				code = fail(err.Error())
			}
		}
	}
	eachStream := func(verb string, do func(i int, name string) error) {
		for i, name := range streams {
			if code != 0 {
				break
			}
			if ctx.Err() != nil {
				code = fail("interrupted: " + name + " not " + verb)
				break
			}
			if err := do(i, name); err != nil {
				code = fail(err.Error())
			}
		}
	}
	exportStreams := func(env []string) {
		eachStream("exported", func(_ int, name string) error {
			return exportStream(ctx, cwd, projectDir, name, env)
		})
	}
	importStreams := func(last bool) {
		eachStream("imported", func(i int, name string) error {
			return importStream(ctx, name, last && i == len(streams)-1)
		})
	}
	var restoreErr error
	for _, step := range copyOrder(cloned, slices.ContainsFunc(stopped, func(name string) bool {
		s, _ := cli.SyncFind(services, name)
		return slices.Contains(streams, name) || s.Stop == cli.StopAlways
	}), len(streams) > 0) {
		switch step.do {
		case copyFilesStep:
			copyFiles(step.last)
		case exportStep:
			if step.nothingStopped {
				exportStreams(dataHookEnv(services, nil))
			} else {
				exportStreams(env)
			}
		case startStep:
			restoreErr = restoreParent()
		case importStep:
			importStreams(step.last)
		}
	}
	copied := code == 0
	if restoreErr != nil {
		code = fail(restoreErr.Error())
	}
	return finish(code, copied)
}

// A copy's steps, in the order copyOrder gives them.
const (
	copyFilesStep = iota
	exportStep
	startStep
	importStep
)

// copyStep is one step of a push's copy: last says it is the child's last
// write, nothingStopped that an export runs told nothing is stopped.
type copyStep struct {
	do                   int
	last, nothingStopped bool
}

// copyOrder is the order of a push's copy. Every stream is exported into
// the child's spools first, then the parent's services start, then the
// child imports them: an import reads its spool, never the parent, so the
// parent is not down through a load. From a clone the rsync comes last, and
// the exports come before the start only when the set holds a stream or a
// service stopped for every copy (held: down while another's data is
// exported, so its files and the dump are of one moment); after it
// otherwise, told nothing is stopped.
func copyOrder(cloned, held, streams bool) []copyStep {
	if !cloned {
		return []copyStep{{do: copyFilesStep, last: !streams}, {do: exportStep}, {do: startStep}, {do: importStep, last: true}}
	}
	if held {
		return []copyStep{{do: exportStep}, {do: startStep}, {do: importStep}, {do: copyFilesStep, last: true}}
	}
	return []copyStep{{do: startStep}, {do: exportStep, nothingStopped: true}, {do: importStep}, {do: copyFilesStep, last: true}}
}

// pushInputs is what a push copies, as its checks read it.
type pushInputs struct {
	services []cli.SyncService
	streams  []string
	dirs     []string
	vols     []cli.Volume
	child    []childService
	// childUIDs are the child's own uids, from its list: what the copy maps the parent's
	// owners to (uids.Map).
	childUIDs uids.Map
}

// pushChecks is everything that can refuse a push before it changes
// anything on this side. A nil result ends the push with the code: a
// refusal, or nothing to copy.
func pushChecks(ctx context.Context, cwd, projectDir string, reset bool) (*pushInputs, int) {
	// The data's history the child's side checked and takes over: this
	// side's must be the ones the preflight read (a release of this
	// environment since would copy data another image wrote).
	if sum := os.Getenv(images.SyncImagesSumEnv); sum != "" {
		rel := remote.ReleaseFile(projectDir, "")
		set, err := serverImages(cwd, composeName(cwd), errOut)
		if err != nil {
			return nil, fail(err.Error())
		}
		if images.Sum(set.ParentData(filepath.Dir(cwd), rel)) != sum {
			h := sessionHint(cwd)
			who := "this environment"
			if h.Address != "" {
				who = "@" + h.Address
			}
			return nil, failErr(&report.Failure{Msg: who + "'s data changed while this sync waited (a release of it, a restore or an import): nothing copied",
				Remedies: []report.Remedy{offer(report.Fix, "sync again:", h.Command, "sync again")}})
		}
	}
	_, services, err := cli.SyncServices(cwd, os.Environ())
	if err != nil {
		return nil, failErr(err)
	}
	streams, err := cli.SyncCustomServices(services)
	if err != nil {
		return nil, fail(err.Error())
	}
	dirs := cli.SyncDirs(services)
	vols := copiedVolumes(services)
	// What the rsync would change under a running service of the child,
	// left running by its own labels, and a stream the child would not
	// import, are mismatches, not a sync: refused before anything stops.
	// So is an import's mark on the child for a service this side does
	// not copy: only a sync that writes it may clear it. Asked even with
	// nothing to copy here, for that mark.
	child, mark, restoreMark, childUIDs, err := childServices(ctx)
	if err != nil {
		return nil, fail(err.Error())
	}
	// One plan for the copy, on one server or across two: an entry or a volume the child's
	// labels do not name (its release mounts another) is not copied, said here, before
	// anything stops.
	dirs, vols = childNamed(dirs, vols, child)
	// A restore that did not complete on the child: a sync clears its
	// mark only by copying every service of the snapshot, all of each.
	if len(restoreMark) > 0 && !reset {
		var missing []string
		for _, r := range restoreMark {
			if m, ok := copiesService(ctx, projectDir, services, streams, r.Name, r.Dirs, r.Volumes); !ok {
				missing = append(missing, r.Name+cmp.Or(" ("+strings.Join(m, ", ")+")", ""))
			}
		}
		if len(missing) > 0 {
			report.Fail(&report.Failure{Msg: "a restore into the child did not complete, and the parent does not copy all of " + strings.Join(missing, ", ") + ": a sync completes it only by copying every service of the snapshot: nothing changed",
				Remedies: []report.Remedy{report.Fix("restore it again on the child (its snapshots):", "devopsy @"+childHint()+" --snapshots"),
					report.Fix("start it over from the parent:", "devopsy @"+childHint()+" --reset")}})
			return nil, 1
		}
	}
	// A reset wipes the child whatever its mark: completed, it starts
	// over from this side's data.
	if mark != "" && !reset {
		var childDirs, childVols []string
		for _, c := range child {
			if c.Name == mark {
				childDirs, childVols = c.Dirs, c.Volumes
			}
		}
		if missing, ok := copiesService(ctx, projectDir, services, streams, mark, childDirs, childVols); !ok {
			ref := childHint()
			fixes := remote.ImportFixes(ref, mark, true)
			msg := "the import of " + mark + " into the child did not complete, and the parent does not copy " + mark + ": a sync completes it only by copying it: nothing changed"
			if len(missing) > 0 {
				msg = "the import of " + mark + " into the child did not complete, and the parent does not copy " + strings.Join(missing, ", ") + ", which the child's " + mark + " mounts: a sync completes it only by copying all of it: nothing changed"
			}
			report.Fail(&report.Failure{Msg: msg, Remedies: fixes})
			return nil, 1
		}
	}
	nothing := !slices.ContainsFunc(services, cli.SyncService.Copies) || len(dirs) == 0 && len(vols) == 0 && len(streams) == 0
	if reset && !nothing && len(streams) == 0 {
		// The rsync skips an entry or a volume missing here: with none
		// present it would write nothing, and nothing wipes without a
		// write.
		mnt, _ := filepath.EvalSymlinks(filepath.Join(projectDir, "mnt"))
		nothing = (mnt == "" || !slices.ContainsFunc(dirs, func(d string) bool { return fileExists(filepath.Join(mnt, d)) })) &&
			!slices.ContainsFunc(vols, func(v cli.Volume) bool { ok, _ := volumeExists(ctx, v.Name); return ok })
	}
	if nothing && reset {
		// It would only empty the child: --destroy and a release do that.
		return nil, fail("the parent has no data to start the child over from (no service with " + cli.DataLabel + "=true whose copy carries entries of mnt or named volumes, or runs its scripts): nothing reset")
	}
	if !slices.ContainsFunc(services, cli.SyncService.Copies) {
		report.Info("nothing to sync: no service has data a copy carries (" + cli.DataLabel + "=true, " + cli.DataCopyLabel + " not " + cli.CopyNone + ")")
		return nil, 0
	}
	if len(dirs) == 0 && len(vols) == 0 && len(streams) == 0 {
		report.Info("nothing to sync: no bind mounts under .devopsy/mnt or named volumes for the services copied as " + cli.DataCopyLabel + "=" + cli.CopyVolumes)
		return nil, 0
	}
	// Everything that can refuse, before anything changes on this side.
	if len(streams) > 0 && !isExecutable(dataHookFile(projectDir, "export")) {
		return nil, fail(fmt.Sprintf("%s labeled %s=%s: the parent's release needs an executable .devopsy/capabilities/%s/export", strings.Join(streams, ", "), cli.DataCopyLabel, cli.CopyCustom, cli.DataCapability))
	}
	// A reset takes the child's services down before it copies: none
	// runs under the copy.
	var conflicts []string
	if !reset {
		conflicts = syncConflicts(services, child)
	}
	mismatches := streamMismatches(services, streams, child)
	if len(conflicts)+len(mismatches) > 0 {
		// A label from a variable the parent's inherit: names follows in
		// the same sync (the child reads the pending inherited file); one
		// in the child's own shared/.env wins over it.
		fixes := []report.Remedy{report.Fix("label it alike on both sides (a variable the parent's inherit: names keeps them so; the child's own shared/.env wins over it)")}
		if len(conflicts) > 0 {
			fixes = append(fixes, report.Fix(cli.DataStopLabel+"="+cli.StopImport+" on the child's service, to stop it for the sync"), report.Fix(cli.DataLabel+"=true on the child's service ("+cli.DataCopyLabel+"="+cli.CopyVolumes+"), to copy under it running"))
		}
		report.Fail(&report.Failure{Msg: "the child's data labels do not match the parent's: nothing changed", Details: append(conflicts, mismatches...), Remedies: fixes})
		return nil, 1
	}
	for _, msg := range stopMismatches(services, child) {
		report.Warn(msg)
	}
	if len(dirs)+len(vols) > 0 {
		if err := ensureUtilImage(ctx); err != nil {
			return nil, fail(err.Error())
		}
		// Across servers the child's too, before anything stops here: a
		// weekly rebuild there (a pull of its base) would otherwise lengthen
		// this side's downtime, in its receive script.
		if os.Getenv(remote.SyncToEnv) != "" {
			if err := childUtilImage(ctx); err != nil {
				return nil, fail(err.Error())
			}
		}
	}
	return &pushInputs{services, streams, dirs, vols, child, childUIDs}, 0
}

// cloneContainer starts the containers of a push's or an export's clone
// (id: its sync's, export.<pid>) in the parent env: remote.TaskSource,
// never the sync's own task (remote.SyncTask), which the child's holder
// removes as writers into the child: it must not end the parent's clone
// removal. The next holder of the parent's sync lock removes what a
// killed devopsy left (removeLeftoverClones).
func cloneContainer(env, id string) container {
	return newContainer("sync", env, "parent-"+id, remote.TaskSource)
}

// cloneCheck says, before anything stops, whether src, the data of the
// environment env, clones into base's SyncClonePrefix<id> by reflinks
// (reflinks), and warns when the room for the clone is short there:
// neither belongs in the downtime.
func cloneCheck(ctx context.Context, env, base, id string, src dataSet) bool {
	dir := filepath.Join(base, remote.SyncClonePrefix+id)
	if !reflinks(ctx, cloneContainer(env, id).with("-reflink"), dir, src) {
		_ = os.Remove(dir)
		return false
	}
	if data, err := duData(ctx, newContainer("sync", env, "", remote.TaskSource), src); err == nil && freeBytes(base) < data {
		report.Warn(fmt.Sprintf("%s free beside %s of data at %s: the clone takes room as the services write while the copy is made", size(freeBytes(base)), size(data), base))
	}
	return true
}

// syncClone clones src into base's SyncClonePrefix<id> (cloneCheck said
// it clones), saying so, and reports where; false for a clone that fails
// though the check passed (another filesystem inside an entry), warned
// and removed: the copy is made from the stopped data then.
func syncClone(ctx context.Context, env, base, id string, src dataSet) (string, bool) {
	dir := filepath.Join(base, remote.SyncClonePrefix+id)
	if err := cloneData(ctx, cloneContainer(env, id).with("-clone"), dir, src); err != nil {
		if ctx.Err() == nil {
			report.Default().Sayf(report.WarnLevel, "%v: copying from the stopped data instead", err)
		}
		if rerr := removeClone(context.Background(), cloneContainer(env, id).with("-unclone"), base, filepath.Base(dir)); rerr != nil {
			report.Warn("removing the sync's clone: " + rerr.Error())
		}
		return "", false
	}
	report.Info("the data clones by reflinks: the services start again while the copy is made from the clone")
	return dir, true
}

// removeLeftoverClones removes the clones a push or an export of the
// environment env killed outright left in base (remote.SyncClonePrefix),
// and their containers (remote.TaskSource), as root: the caller holds
// the sync lock, so none is in use.
func removeLeftoverClones(env, base string) error {
	left, _ := filepath.Glob(filepath.Join(base, remote.SyncClonePrefix+"*"))
	if len(left) == 0 {
		return nil
	}
	if err := removeLeft(env, remote.TaskSource); err != nil {
		return err
	}
	for _, dir := range left {
		report.Info("removing " + filepath.Base(dir) + ", a clone an earlier copy left")
		if err := removeClone(context.Background(), newContainer("sync", env, strconv.Itoa(os.Getpid())+"-unclone", remote.TaskSource), base, filepath.Base(dir)); err != nil {
			return fmt.Errorf("removing %s: %w", dir, err)
		}
	}
	return nil
}

// copiesService reports whether this side's copy writes all of service
// on the child: a custom one among streams, or a volumes one whose every
// entry the child mounts (childDirs, from its list; this side's own
// entries without them) this side copies and has (syncRsync skips a
// missing one, and the copy of the others would complete, leaving what
// a cut import half wrote there). missing are the entries it lacks.
func copiesService(ctx context.Context, projectDir string, services []cli.SyncService, streams []string, service string, childDirs, childVols []string) (missing []string, ok bool) {
	s, found := cli.SyncFind(services, service)
	switch {
	case !found || !s.Copies():
		return nil, false
	case s.Copy == cli.CopyCustom:
		return nil, slices.Contains(streams, service)
	}
	mnt, err := filepath.EvalSymlinks(filepath.Join(projectDir, "mnt"))
	if err != nil {
		return nil, false
	}
	copied, copiedVols := cli.SyncDirs(services), copiedVolumes(services)
	want, wantVols := childDirs, childVols
	if len(want) == 0 && len(wantVols) == 0 {
		want, wantVols = s.Dirs, cli.VolumeKeys(s.Volumes)
	}
	for _, d := range want {
		if !slices.Contains(copied, d) || !fileExists(filepath.Join(mnt, d)) {
			missing = append(missing, "./mnt/"+d)
		}
	}
	for _, k := range wantVols {
		i := slices.IndexFunc(copiedVols, func(v cli.Volume) bool { return v.Key == k })
		ok := i >= 0
		if ok {
			ok, _ = volumeExists(ctx, copiedVols[i].Name)
		}
		if !ok {
			missing = append(missing, "the volume "+k)
		}
	}
	return missing, len(want)+len(wantVols) > 0 && len(missing) == 0
}

// dataHookFile is the data capability's action in the project at
// projectDir (its .devopsy/).
func dataHookFile(projectDir, action string) string {
	return filepath.Join(projectDir, "capabilities", cli.DataCapability, action)
}

// dataHookEnv are the variables every data capability action gets about
// its own side: the services by how a copy carries them, and stop, what the operation
// stops there (cli.DataLists).
func dataHookEnv(services []cli.SyncService, stop []string) []string {
	volumes, custom, stops := cli.DataLists(services, stop)
	return []string{remote.DataVolumesEnv + "=" + volumes, remote.DataCustomEnv + "=" + custom, remote.DataStopEnv + "=" + stops}
}

// runDataHook runs the data capability's action (args[0]) with args, in
// the project at cwd, with env over this process's: only when its file is
// there, except export and import, which a custom service needs (their
// callers check first). stdin nil is empty, stdout nil is errOut;
// started, when not nil, gets its pid (its process group's) before the
// hook runs, and the hook runs only once it returned nil
// (hookStartEnv): an import records its writer there, so no hook loads
// unrecorded, whatever happens to this devopsy meanwhile. Its own
// process group, all of it ended when ctx is (a pipeline's commands too,
// a dump and what compresses it).
func runDataHook(ctx context.Context, cwd, projectDir string, env []string, stdin io.Reader, stdout io.Writer, started func(pid int) error, args ...string) error {
	if a := args[0]; a != "export" && a != "import" && !isExecutable(dataHookFile(projectDir, a)) {
		return nil
	}
	self, err := os.Executable()
	if err != nil {
		self = "devopsy"
	}
	report.Info("running 'devopsy --capability " + cli.DataCapability + " " + strings.Join(args, " ") + "'")
	cmd := exec.CommandContext(ctx, self, append([]string{"--capability", cli.DataCapability}, args...)...)
	cmd.Dir = cwd
	// The session's watching is devopsy's, never the hook's: a hook
	// running devopsy --export would take its own /dev/null stdin for a
	// session gone.
	// Its operation holds what the record says it stopped: a devopsy the
	// hook runs leaves those down (settleStops).
	cmd.Env = append(append(slices.DeleteFunc(os.Environ(), func(kv string) bool {
		return strings.HasPrefix(kv, remote.SyncWatchEnv+"=") || strings.HasPrefix(kv, remote.HeartbeatEnv+"=")
	}), env...), remote.HeldStopsEnv+"=1")
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	if stdout == nil {
		cmd.Stdout = errOut
	}
	cmd.Stderr = errOut
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// A cut starts the group's one grace (hookGrace), its leader killed at its end
	// (WaitDelay), what is left of the group after it (below): never a second grace.
	group := ending{group: true, grace: hookGrace}
	var cut atomic.Int64
	cmd.Cancel = func() error {
		cut.Store(time.Now().UnixNano())
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	}
	cmd.WaitDelay = hookGrace
	var gate, gated *os.File
	if started != nil {
		if gated, gate, err = os.Pipe(); err != nil {
			return err
		}
		defer gate.Close()
		cmd.ExtraFiles = []*os.File{gated}
		cmd.Env = append(cmd.Env, hookStartEnv+"=1")
	}
	err = cmd.Start()
	if gated != nil {
		gated.Close()
	}
	if err == nil {
		if started != nil {
			// No byte, the hook's devopsy runs nothing: a failed
			// record, or this devopsy gone before writing it.
			if err = started(cmd.Process.Pid); err == nil {
				_, err = gate.Write([]byte{0})
			}
			gate.Close()
		}
		if werr := cmd.Wait(); err == nil {
			err = werr
		}
	}
	// What the hook left running in its group (a child it put in the
	// background) ends with it, killed once hookGrace passed since its
	// first SIGTERM (a cut's, else this one): hooks run in the
	// foreground, and nothing of one may write into a child past its
	// sync. What it started outside its group (setsid, docker exec -d) is
	// its own.
	if cmd.Process != nil && groupAlive(cmd.Process.Pid) {
		report.Warn("the data capability's " + strings.Join(args, " ") + " left processes running: ending them (hooks run in the foreground)")
		if at := cut.Load(); at != 0 {
			group.grace -= time.Since(time.Unix(0, at))
			group.rest([]int{cmd.Process.Pid})
		} else {
			group.end([]int{cmd.Process.Pid})
		}
		if errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState != nil && cmd.ProcessState.Success() {
			err = nil
		}
	}
	return interrupted(ctx, err)
}

// hookStartEnv tells the devopsy runDataHook starts that its hook runs
// only once a byte comes on fd 3, which runDataHook sends after started:
// awaitHookStart, before anything else.
const hookStartEnv = "DEVOPSY_INTERNAL_HOOK_START"

// awaitHookStart reads the byte hookStartEnv announces and reports
// whether it came; the variable goes, so nothing the hook runs sees it.
func awaitHookStart() bool {
	os.Unsetenv(hookStartEnv)
	f := os.NewFile(3, "hook start")
	defer f.Close()
	var b [1]byte
	n, _ := f.Read(b[:])
	return n == 1
}

// exportStream is the first half of a custom service's copy: the
// parent's export writes its data into a spool file in the child's
// directory (on the same server directly, across servers through an SSH
// session to the child), and only once every export exited 0 does the
// child's --sync-services import read it (importStream), the parent's
// services started again meanwhile: the import never reads the parent.
// A cut export never reaches the import; its partial spool is removed
// here on the same server, by the child's finish across servers.
func exportStream(ctx context.Context, cwd, projectDir, name string, env []string) error {
	spool := remote.StreamSpool(os.Getenv(remote.SyncToBaseEnv), name, os.Getenv(remote.SyncIDEnv))
	to := os.Getenv(remote.SyncToEnv)
	report.Info("exporting " + name)
	var err error
	if to == "" {
		var f *os.File
		if f, err = os.OpenFile(spool, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600); err != nil {
			return fmt.Errorf("the spool for %s: %w", name, err)
		}
		err = runDataHook(ctx, cwd, projectDir, env, nil, f, nil, "export", name)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			_ = os.Remove(spool)
		}
	} else {
		err = exportInto(ctx, cwd, projectDir, name, env, to)
	}
	if err != nil {
		return fmt.Errorf("export %s: %w: nothing imported", name, err)
	}
	if ctx.Err() != nil {
		return interrupted(ctx, nil)
	}
	return nil
}

// importStream runs the child's --sync-services import of name, from
// the spool its export filled (exportStream), last for the copy's last
// write.
func importStream(ctx context.Context, name string, last bool) error {
	self, err := os.Executable()
	if err != nil {
		self = "devopsy"
	}
	importArgs := []string{cli.SyncExecFlag, cli.SyncServicesFlag, "import", name}
	if last {
		importArgs = append(importArgs, "last")
	}
	trace(append([]string{"devopsy"}, importArgs...))
	cmd := exec.CommandContext(ctx, self, importArgs...)
	cmd.Stdout, cmd.Stderr = childErr(), childErr()
	// The import watches its stdin (SyncWatchEnv, passed on by
	// --sync-exec): a pipe kept open until the import ends or the sync is
	// cancelled, so an import on another server stops as soon as this
	// side is gone, as the push does, instead of writing on while the
	// holder restores. On this server it gets SIGTERM too. Either way it
	// ends its own and removes the spool.
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	var closeOnce sync.Once
	closeW := func() { closeOnce.Do(func() { w.Close() }) }
	defer closeW()
	stopWatch := context.AfterFunc(ctx, closeW)
	defer stopWatch()
	defer heartbeat(w)()
	cmd.Stdin = r
	cmd.Env = append(os.Environ(), remote.SyncWatchEnv+"=1")
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = importGrace
	err = cmd.Start()
	r.Close()
	if err == nil {
		err = cmd.Wait()
	}
	if err != nil {
		if ctx.Err() != nil {
			return interrupted(ctx, err)
		}
		return fmt.Errorf("import %s: %w", name, err)
	}
	return nil
}

// childSSHArgs are ssh's arguments for a session from the parent's
// server to the child's (to) asking req of it, with the sync's key, whose
// forced command takes the request (--sync-child): -o option,
// remote.ChildSSH, -T, extra, the sync's port; traced.
func childSSHArgs(to string, req syncRequest, option string, extra ...string) []string {
	args := append([]string{"-o", option}, remote.ChildSSH()...)
	args = append(append(args, "-T"), extra...)
	if p := os.Getenv(remote.SyncSSHPortEnv); p != "" {
		args = append(args, "-p", p)
	}
	if b, err := strconv.Atoi(os.Getenv(remote.HeartbeatEnv)); err == nil {
		req.Beat = b
	}
	req.Command = remote.Command
	data, _ := json.Marshal(req)
	trace(append([]string{"ssh"}, append(args, to, string(data))...))
	return append(args, to, string(data))
}

// exportInto runs the export of name with its stdout written to its spool
// on the child's server (to), which the child names (a spool request).
// Both must succeed.
func exportInto(ctx context.Context, cwd, projectDir, name string, env []string, to string) error {
	sshArgs := childSSHArgs(to, syncRequest{Spool: name}, "ClearAllForwardings=yes")
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	cat := remote.SSHCommandContext(ctx, sshArgs...)
	cat.Stdin, cat.Stdout, cat.Stderr = r, childErr(), childErr()
	if err := cat.Start(); err != nil {
		r.Close()
		w.Close()
		return err
	}
	r.Close()
	exported := runDataHook(ctx, cwd, projectDir, env, nil, w, nil, "export", name)
	w.Close()
	written := cat.Wait()
	// A session that failed first makes the export fail too (a broken
	// pipe): its own error says why.
	if written != nil && ctx.Err() == nil {
		return fmt.Errorf("writing it into %s: %w", to, written)
	}
	return exported
}

// childService is a line of the child's --sync-services list: a service,
// how a copy carries its data there (volumes, custom or none) and its
// stop word, its
// containers' state (running, exited..., none without one), its
// entries of mnt, the owners of those it owns (entry to <uid>:<gid>,
// cli.MntOwnerLabel), and its named volumes, by key.
type childService struct {
	Name, Copy, Stop, State string
	Dirs, Volumes           []string
	Owners                  map[string]string
	// Reflink is its cli.DataCopyReflinkLabel.
	Reflink bool
	// Kinds are its entries the child has, each a file, a dir or a link (listKinds).
	Kinds map[string]string
}

// listReflink is the list's seventh field for a service labeled
// cli.DataCopyReflinkLabel=true, empty otherwise.
const listReflink = "reflink"

// childShares are the entries and volumes (by key: no entry is named
// like one) the child's labels share with the parent by reflinks (its
// list's seventh field).
func childShares(child []childService) map[string]bool {
	shares := map[string]bool{}
	for _, c := range child {
		if !c.Reflink {
			continue
		}
		for _, d := range append(slices.Clone(c.Dirs), c.Volumes...) {
			shares[d] = true
		}
	}
	return shares
}

// childOwners are the owners of the child's entries, from its list: what
// the rsync gives every file it writes there (--chown), so a parent's
// owners never land on the child. The child's own check refuses two
// owners on one entry.
// childNamed are dirs and vols, the parent's to copy, that the child's labels name too, the
// rest said and left out: the child mounts none of them, and its receive refuses what its
// labels do not name.
func childNamed(dirs []string, vols []cli.Volume, child []childService) ([]string, []cli.Volume) {
	var named, keys []string
	for _, c := range child {
		named, keys = append(named, c.Dirs...), append(keys, c.Volumes...)
	}
	var d []string
	for _, e := range dirs {
		if slices.Contains(named, e) {
			d = append(d, e)
		} else {
			report.Info("mnt/" + e + " not copied: the child's labels name no such entry")
		}
	}
	var v []cli.Volume
	for _, vol := range vols {
		if slices.Contains(keys, vol.Key) {
			v = append(v, vol)
		} else {
			report.Info("the volume " + vol.Key + " not copied: the child's labels name no such volume")
		}
	}
	return d, v
}

// kindMismatch refuses an entry the parent copies that the child has as another kind (a file
// for a directory), before anything stops: the copy would fail at that entry, past the ones
// before it. A link, and an empty directory for a file, are refused across servers only, as
// the receive refuses them: on one server the rsync mounts the child's mnt whole, a link
// there is the child's data on another disk, and an empty directory is what its first release
// made for an entry it did not know is a file, which the rsync replaces. A reset wipes the
// child's entries first, so none is refused there.
func kindMismatch(src dataSet, child []childService, reset, across bool) error {
	if reset {
		return nil
	}
	kinds := childKinds(child)
	for _, e := range src.entries {
		want := "dir"
		if slices.Contains(src.files, e) {
			want = "file"
		}
		switch k := kinds[e]; {
		case k == "link" && across:
			return fmt.Errorf("the child's mnt/%s is a symbolic link: nothing copied", e)
		case k == "empty" && want == "file" && across:
			return fmt.Errorf("the child's mnt/%s is a directory and the parent's a file: make it a file there, or start it over (--reset): nothing copied", e)
		case k == "link", k == "empty":
		case k != "" && k != want:
			return fmt.Errorf("the child's mnt/%s is a %s and the parent's a %s: make it a %s there, or start it over (--reset): nothing copied", e, kindName(k), kindName(want), kindName(want))
		}
	}
	return nil
}

func kindName(k string) string {
	if k == "dir" {
		return "directory"
	}
	return k
}

// childKinds are the kinds of the entries the child has (its list's eighth field).
func childKinds(child []childService) map[string]string {
	kinds := map[string]string{}
	for _, c := range child {
		for e, k := range c.Kinds {
			kinds[e] = k
		}
	}
	return kinds
}

// listKinds is a service's kinds column in --sync-services list: <entry>=file|dir|empty|link
// for each of its entries mnt has, space separated, empty an empty directory (one a first
// release made for its start, the entry's kind not known yet).
func listKinds(mnt string, s cli.SyncService) string {
	var out []string
	for _, d := range s.Dirs {
		fi, err := os.Lstat(filepath.Join(mnt, d))
		switch {
		case err != nil:
		case fi.Mode()&os.ModeSymlink != 0:
			out = append(out, d+"=link")
		case fi.IsDir():
			if ents, err := os.ReadDir(filepath.Join(mnt, d)); err == nil && len(ents) == 0 {
				out = append(out, d+"=empty")
			} else {
				out = append(out, d+"=dir")
			}
		default:
			out = append(out, d+"=file")
		}
	}
	return strings.Join(out, " ")
}

func childOwners(child []childService) map[string]string {
	owners := map[string]string{}
	for _, c := range child {
		for e, o := range c.Owners {
			owners[e] = o
		}
	}
	return owners
}

// listOwners is a service's owners column in --sync-services list:
// <entry>=<uid>:<gid> for each entry it owns, space separated (entries
// have no whitespace, owners no =).
func listOwners(s cli.SyncService) string {
	var out []string
	if s.Owner != "" {
		for _, d := range s.Writable {
			out = append(out, d+"="+s.Owner)
		}
	}
	return strings.Join(out, " ")
}

// listMark starts the list's line for the child's import mark, followed
// by a tab and the service: no service is named so.
const listMark = "!import"

// restoreMarkNeed is what a parent's devopsy needs to sync into a child
// a restore left marked: the flag that came with restores' marks.
const restoreMarkNeed = "snapshot-step"

// listRestore starts the child's list's lines for a restore's mark: one
// per service with data of the snapshot it names, its entries and
// volumes, which a sync must copy all of to clear the mark.
const listRestore = "!restore"

// childServices asks the child's release for its services, and the
// service of its import's mark if any, through --sync-exec, after it
// prepared them: across servers the sync's first session there, which
// checks the child's devopsy for needs too.
func childServices(ctx context.Context) ([]childService, string, []childService, uids.Map, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, "", nil, uids.Map{}, err
	}
	var out bytes.Buffer
	cmd := exec.CommandContext(ctx, self, cli.SyncExecFlag, cli.SyncServicesFlag, "list")
	cmd.Stdout, cmd.Stderr = &out, childErr()
	if err := cmd.Run(); err != nil {
		return nil, "", nil, uids.Map{}, fmt.Errorf("listing the child's services: %w", err)
	}
	services, mark, restore := parseChildServices(out.String())
	m, err := parseChildUIDs(out.String())
	return services, mark, restore, m, err
}

// listUIDs starts the child's list's line of its own two uids, the environment's and its
// project's (uids.Map), what a copy into it maps the parent's owners to: no service is
// named so.
const listUIDs = "!uids"

// parseChildUIDs reads the child's own uids from its list (listUIDs): a list without them
// refuses the copy, whose map would otherwise give the parent's files to no one's uid.
func parseChildUIDs(out string) (uids.Map, error) {
	for _, line := range strings.Split(out, "\n") {
		f := strings.Split(strings.TrimRight(line, "\r"), "\t")
		if len(f) != 3 || f[0] != listUIDs {
			continue
		}
		env, err := uids.ParseUID(f[1])
		if err != nil {
			break
		}
		project, err := uids.ParseUID(f[2])
		if err != nil {
			break
		}
		return uids.Map{Env: env, Project: project}, nil
	}
	return uids.Map{}, errors.New("the child's list gives no uids of its own: nothing copied")
}

// ownMap is the uid map of the environment at cwd, the receiving side of a copy: its own
// two uids as its load gives them (cli.UIDEnv, cli.ProjectUIDEnv; in a release the
// server's claims, without a target the plain hashes under the caller's).
func ownMap(cwd string) (uids.Map, error) {
	envUID, projectUID, err := cli.LoadedUIDs(cwd, os.Environ())
	if err != nil {
		return uids.Map{}, err
	}
	env, err := uids.ParseUID(envUID)
	if err != nil {
		return uids.Map{}, fmt.Errorf("%s: %w", cli.UIDEnv, err)
	}
	project, err := uids.ParseUID(projectUID)
	if err != nil {
		return uids.Map{}, fmt.Errorf("%s: %w", cli.ProjectUIDEnv, err)
	}
	return uids.Map{Env: env, Project: project}, nil
}

// childUtilImage gets the child's server's devopsy-util ready
// (remote.UtilImageFlag) through --sync-exec, in a session of its own.
func childUtilImage(ctx context.Context) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, self, cli.SyncExecFlag, remote.UtilImageFlag)
	cmd.Stdout, cmd.Stderr = childErr(), childErr()
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("getting the child's server's %s ready: %w", remote.UtilImage, err)
	}
	return nil
}

// parseChildServices reads --sync-services list: per service its name,
// label (<copy>+<stop word>), state, entries, owners (listOwners),
// volumes and listReflink,
// the import mark's line (listMark), whose service it returns, and a
// restore mark's (listRestore), its services with their entries and
// volumes.
func parseChildServices(out string) (services []childService, mark string, restore []childService) {
	// Lines one by one: the last service's entries may be empty, its
	// line ending in a tab.
	for _, line := range strings.Split(out, "\n") {
		f := strings.Split(strings.TrimRight(line, "\r"), "\t")
		if len(f) == 2 && f[0] == listMark {
			mark = f[1]
			continue
		}
		if len(f) == 4 && f[0] == listRestore {
			restore = append(restore, childService{Name: f[1], Dirs: strings.Fields(f[2]), Volumes: strings.Fields(f[3])})
			continue
		}
		if len(f) < 4 {
			continue
		}
		copy, stop, _ := strings.Cut(f[1], "+")
		c := childService{Name: f[0], Copy: copy, Stop: cmp.Or(stop, cli.StopNever), State: f[2], Dirs: strings.Fields(f[3]), Owners: map[string]string{}}
		if len(f) > 4 {
			for _, eo := range strings.Fields(f[4]) {
				if i := strings.LastIndex(eo, "="); i > 0 {
					c.Owners[eo[:i]] = eo[i+1:]
				}
			}
		}
		if len(f) > 5 {
			c.Volumes = strings.Fields(f[5])
		}
		if len(f) > 6 {
			c.Reflink = f[6] == listReflink
		}
		if len(f) > 7 {
			c.Kinds = map[string]string{}
			for _, ek := range strings.Fields(f[7]) {
				if e, k, ok := strings.Cut(ek, "="); ok {
					c.Kinds[e] = k
				}
			}
		}
		services = append(services, c)
	}
	return services, mark, restore
}

// streamMismatches names the services one side copies as custom and the
// other does not: a parent custom one the child does not label custom
// (its import would refuse it, after the rsync and the streams before
// it), and a child custom one the parent copies as volumes (its import
// would never run).
// Refused before anything stops, with the way out (labelsAlike).
func streamMismatches(parent []cli.SyncService, streams []string, child []childService) []string {
	var out []string
	for _, name := range streams {
		i := slices.IndexFunc(child, func(c childService) bool { return c.Name == name })
		switch {
		case i < 0:
			out = append(out, fmt.Sprintf("the parent streams %s (%s=%s) and the child has no service %s", name, cli.DataCopyLabel, cli.CopyCustom, name))
		case child[i].Copy != cli.CopyCustom:
			out = append(out, fmt.Sprintf("the parent streams %s (%s=%s) and the child copies it as %s: its import would refuse it", name, cli.DataCopyLabel, cli.CopyCustom, childCopy(child[i])))
		}
	}
	for _, c := range child {
		if p, ok := cli.SyncFind(parent, c.Name); ok && c.Copy == cli.CopyCustom && p.Copy == cli.CopyVolumes {
			out = append(out, fmt.Sprintf("the child streams %s (%s=%s) and the parent copies it as files (%s=%s): its import would never run", c.Name, cli.DataCopyLabel, cli.CopyCustom, cli.DataCopyLabel, cli.CopyVolumes))
		}
	}
	return out
}

// stopMismatches names the services whose stop word differs between the
// sides (parent import, child never from its own shared/.env): the child
// then serves, or stops, otherwise than the parent's labels say. Only
// said.
func stopMismatches(parent []cli.SyncService, child []childService) []string {
	var out []string
	for _, c := range child {
		if p, ok := cli.SyncFind(parent, c.Name); ok && p.Stop != c.Stop {
			out = append(out, fmt.Sprintf("%s is %s=%s on the parent and %s on the child, which stops it by its own", c.Name, cli.DataStopLabel, p.Stop, c.Stop))
		}
	}
	return out
}

// syncListLabel is a service's label column in --sync-services list: how
// a copy carries its data (volumes, custom, or none, which a service
// without data has too), + and its stop word.
func syncListLabel(s cli.SyncService) string {
	return s.Copy + "+" + s.Stop
}

// childCopy says how the child's service c is copied, for a message.
func childCopy(c childService) string {
	if c.Copy == cli.CopyNone {
		return "nothing (no data, or " + cli.DataCopyLabel + "=" + cli.CopyNone + ")"
	}
	return cli.DataCopyLabel + "=" + c.Copy
}

// syncConflicts names the child's services the rsync would change under:
// running, with an entry the parent copies among their mounts, and not
// copied as volumes there (which says so on purpose). One the child's
// side stopped is not running any more; one copied as custom, as none or
// without data is left running, and the two sides disagree.
func syncConflicts(parent []cli.SyncService, child []childService) []string {
	dirs, vols := cli.SyncDirs(parent), cli.SyncVolumes(parent)
	if len(dirs)+len(vols) == 0 {
		return nil
	}
	copied := func(d string) bool { return slices.Contains(dirs, d) }
	from := func(d string) string {
		for _, s := range parent {
			if s.Copy == cli.CopyVolumes && slices.Contains(s.Dirs, d) {
				return s.Name + " (" + cli.DataCopyLabel + "=" + s.Copy + ")"
			}
		}
		return "another service"
	}
	var conflicts []string
	for _, c := range child {
		if c.State != "running" && c.State != "restarting" || c.Copy == cli.CopyVolumes {
			continue
		}
		// One line per service: its first entry, else its first volume.
		what := ""
		if i := slices.IndexFunc(c.Dirs, copied); i >= 0 {
			what = "mnt/" + c.Dirs[i] + " would change under it: the parent copies it for " + from(c.Dirs[i])
		} else if i := slices.IndexFunc(c.Volumes, func(k string) bool { return slices.Contains(vols, k) }); i >= 0 {
			what = "the volume " + c.Volumes[i] + " would change under it: the parent copies it"
		}
		if what != "" {
			conflicts = append(conflicts, fmt.Sprintf("the child's %s is running, copied as %s, and %s", c.Name, childCopy(c), what))
		}
	}
	return conflicts
}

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
	report.Info(err.Error())
	return 1
}

// rsyncEntry copies the entry d of the mnt srcMnt into dstMnt's, as
// root in the util image (remote.RsyncCopy, opts after it), in the
// container c: a file entry in place (a container bind-mounts
// the file's inode, and a replaced file would leave it reading the old
// one until recreated). Files vanished during the copy (rsync's 24) are
// a notice; a failure says the entry is half copied.
func rsyncEntry(ctx context.Context, c container, srcMnt, dstMnt, d string, file bool, opts ...string) error {
	report.Info("rsync mnt/" + d)
	run := append(append([]string{"-v", srcMnt + ":/src:ro", "-v", dstMnt + ":/dst", remote.UtilImage}, remote.RsyncCopy...), opts...)
	src, dst := "/src/"+d+"/", "/dst/"+d+"/"
	if file {
		src, dst = "/src/"+d, "/dst/"
		run = append(run, "--inplace")
	}
	return rsyncRun(ctx, c, append(run, src, dst), "mnt/"+d)
}

// rsyncVolume copies the named volume key from its mount src
// (<name>:/src/<key>:ro) into dst's (<name or dir>:/dst/<key>), as
// rsyncEntry copies an entry.
func rsyncVolume(ctx context.Context, c container, src, dst, key string, opts ...string) error {
	report.Info("rsync volume " + key)
	run := append(append([]string{"-v", src, "-v", dst, remote.UtilImage}, remote.RsyncCopy...), opts...)
	return rsyncRun(ctx, c, append(run, "/src/"+key+"/", "/dst/"+key+"/"), "the volume "+key)
}

// rsyncRun runs args as the util container c, what being what it
// copies, for its notices.
func rsyncRun(ctx context.Context, c container, args []string, what string) error {
	if err := dockerRun(ctx, c, args...); err != nil {
		if ctx.Err() == nil && exitCode(err) == remote.RsyncVanished {
			report.Info("rsync " + what + ": " + remote.RsyncVanishedNotice)
			return nil
		}
		report.Info(what + " " + remote.HalfCopiedNotice)
		if ctx.Err() != nil {
			return interrupted(ctx, err)
		}
		return fmt.Errorf("rsync %s: %w", what, err)
	}
	return nil
}

// shareable is what of src the child's labels share (shares, its list's)
// that a copy into the child may clone: an entry that is a directory on
// both sides, never a link (Docker would mount what it points to, which
// the clone empties as root), made in the child when missing
// (makeEntry); and a volume. The rest is rsynced; whether the data
// clones there is shareInto's to find, before it empties anything.
func shareable(src dataSet, childMnt string, shares map[string]bool) map[string]bool {
	ok := map[string]bool{}
	for _, e := range src.entries {
		if !shares[e] || slices.Contains(src.files, e) {
			continue
		}
		if fi, err := os.Lstat(filepath.Join(src.mnt, e)); err != nil || !fi.IsDir() {
			continue
		}
		if err := makeEntry(childMnt, e); err != nil {
			report.Info("mnt/" + e + ": " + err.Error() + ": rsynced, not shared (" + cli.DataCopyReflinkLabel + ")")
			continue
		}
		ok[e] = true
	}
	for _, v := range src.volumes {
		if shares[v.Key] {
			ok[v.Key] = true
		}
	}
	return ok
}

// shareSpecial and shareNoReflink are shareScript's exits, read by shareInto.
const (
	shareSpecial   = 3
	shareNoReflink = 4
)

// shareScript is shareInto's, for $1 the parent's data and $2 the
// child's. Before anything changes: exit shareSpecial when $1 holds anything but
// files, directories and links, and shareNoReflink when one of its files does not
// clone into $2 by reflinks (the filesystem has none, or they differ).
// Then $2 emptied, never removed, and $1 cloned into it, twice when the
// first fails (a file the live parent removed meanwhile fails cp, which
// goes on with the rest: the second pass finds the tree as it is now),
// and any special file made meanwhile removed. Last, the parent's owners
// mapped to the child's own uids, $3 and $4 (uids.MapScript): a clone
// keeps the owners it is cloned with.
var shareScript = "set -e\n" + uids.MapScript + `[ -z "$(find "$1" \( ! -type f ! -type d ! -type l \) -print -quit)" ] || exit ` + strconv.Itoa(shareSpecial) + `
f=$(find "$1" -type f -print -quit)
if [ -n "$f" ]; then
  cp --reflink=always "$f" "$2/.devopsy-reflink.$$" 2>/dev/null || { rm -f "$2/.devopsy-reflink.$$"; exit ` + strconv.Itoa(shareNoReflink) + `; }
  rm -f "$2/.devopsy-reflink.$$"
fi
find "$2" -mindepth 1 -maxdepth 1 -exec rm -rf {} +
cp -a --reflink=always "$1/." "$2/" || cp -a --reflink=always "$1/." "$2/"
find "$2" \( ! -type f ! -type d ! -type l \) -delete
map_owners "$2" "$3" "$4"
`

// shareMount is the --mount of x at target: a bind of x when it is a
// path (an entry, a clone's volume), else the volume x.
func shareMount(x, target string) (string, error) {
	if filepath.IsAbs(x) {
		return bindMount(x, target)
	}
	return "type=volume,source=" + x + ",target=" + target, nil
}

// shareInto clones src (the parent's entry, or its volume's name or
// clone) into dst (the child's entry, or its volume's name) by reflinks,
// as root in the util image (shareScript), so the child shares the
// parent's blocks until either side writes: ok when it did. cloneless
// when src does not clone into dst: nothing changed, the caller rsyncs
// it and the rest. Any other failure: false, said, and the caller
// rsyncs it, which replaces whatever the clone left.
func shareInto(ctx context.Context, c container, src, dst, what string, m uids.Map) (ok, cloneless bool) {
	from, err := shareMount(src, "/s")
	if err == nil {
		var into string
		if into, err = shareMount(dst, "/d"); err == nil {
			err = dockerRun(ctx, c, append([]string{"--network", "none", "--mount", from + ",readonly", "--mount", into, remote.UtilImage, "sh", "-c", shareScript, "sh", "/s", "/d"}, m.Args()...)...)
		}
	}
	switch {
	case err == nil:
		report.Info(what + " shared with the parent by reflinks (" + cli.DataCopyReflinkLabel + ")")
		return true, false
	case ctx.Err() != nil:
	case exitCode(err) == shareNoReflink:
		return false, true
	case exitCode(err) == shareSpecial:
		report.Info(what + " holds device nodes, FIFOs or sockets, which no copy carries: rsynced, not shared (" + cli.DataCopyReflinkLabel + ")")
	default:
		report.Info(what + ": the clone into the child failed: rsynced (" + cli.DataCopyReflinkLabel + ")")
	}
	return false, false
}

// rsyncdConf serves the entries of mnt and the named volumes being
// copied, each as a module of its name (the volumes mounted at
// /vol/<key>), read-only, as root, so every owner's files are read;
// nothing else under mnt can be asked for (a custom database's datadir,
// the directory of a service without data). The daemon lives for one
// copy and publishes no port.
func rsyncdConf(entries, files, volumes []string) string {
	conf := "uid = 0\ngid = 0\nuse chroot = yes\nread only = yes\n"
	for _, e := range entries {
		if slices.Contains(files, e) {
			// A module is a directory: mnt, filtered down to the file.
			conf += "[" + e + "]\npath = /mnt\ninclude = /" + e + "\nexclude = *\n"
			continue
		}
		conf += "[" + e + "]\npath = " + path.Join("/mnt", e) + "\n"
	}
	for _, v := range volumes {
		conf += "[" + v + "]\npath = " + path.Join("/vol", v) + "\n"
	}
	return conf
}

// syncData is what the push copies as files: dirs (entries of the
// parent's mnt) and vols (its named volumes) that are there on this
// server, each missing one skipped, said.
func syncData(ctx context.Context, projectDir string, dirs []string, vols []cli.Volume) (dataSet, error) {
	mnt, err := filepath.EvalSymlinks(filepath.Join(projectDir, "mnt"))
	if err != nil {
		return dataSet{}, fmt.Errorf("the parent's mnt: %w", err)
	}
	d := dataSet{mnt: mnt}
	// Entries are directories, or files a service bind-mounts alone
	// (./mnt/app.ini): copied into mnt, not as a directory.
	for _, e := range dirs {
		info, err := os.Stat(filepath.Join(mnt, e))
		if err != nil {
			report.Info("mnt/" + e + " does not exist on this server: skipped")
			continue
		}
		d.entries = append(d.entries, e)
		if !info.IsDir() {
			d.files = append(d.files, e)
		}
	}
	for _, v := range vols {
		ok, err := volumeExists(ctx, v.Name)
		if err != nil {
			return dataSet{}, err
		}
		if !ok {
			report.Info("the volume " + v.Key + " does not exist on this server: skipped")
			continue
		}
		d.volumes = append(d.volumes, v)
	}
	return d, nil
}

// in is d as cloneData cloned it into dir: its entries in dir/mnt, each
// volume's files in dir/volumes/<key>, which a copy mounts by path where
// it mounted the volume by name.
func (d dataSet) in(dir string) dataSet {
	c := dataSet{mnt: filepath.Join(dir, "mnt"), entries: d.entries, files: d.files}
	for _, v := range d.volumes {
		c.volumes = append(c.volumes, cli.Volume{Key: v.Key, Name: filepath.Join(dir, "volumes", v.Key)})
	}
	return c
}

// syncRsync copies src (syncData: the parent's data, or its clone, in)
// into the child: its entries into the child's mnt and its volumes into
// the child's volumes of the same keys, replacing what is there
// (--delete), as root in devopsy's util image, owners kept
// (--numeric-ids) unless the child's labels own the entry (owners, from
// its list): then every file it writes is that owner's (--chown). A
// volume keeps the owners it is copied with: its files are its image's
// users'. The child's volumes are there already (its prepare, or a
// reset's wipe, made them): one missing fails before anything is
// written. parent is the parent's compose name, whose daemon an earlier
// push may have left (remote.TaskSource).
// Same server: one container with both mounts. Across servers: an rsync
// daemon on this server with no network, and per entry or volume an SSH
// session with the sync's key whose stdin and stdout are the daemon's, the
// child's rsync at the other end (receiveOne).
func syncRsync(ctx context.Context, src dataSet, parent string, owners map[string]string, shares map[string]bool, m uids.Map, last bool) error {
	toDir, _, err := syncEnv(cli.SyncPushFlag)
	if err != nil {
		return err
	}
	present, files, volumes := src.entries, src.files, src.volumes
	if len(present) == 0 && len(volumes) == 0 {
		return nil
	}
	toProject := os.Getenv(remote.SyncToProjectEnv)

	to := os.Getenv(remote.SyncToEnv)
	syncID, toBase, reset := os.Getenv(remote.SyncIDEnv), os.Getenv(remote.SyncToBaseEnv), os.Getenv(remote.SyncResetEnv) != ""
	if to == "" {
		childMnt, err := filepath.EvalSymlinks(path.Join(toDir, "mnt"))
		if err != nil {
			return fmt.Errorf("the child's mnt: %w", err)
		}
		if !reset {
			// Before the claim: nothing written when one is missing. (A
			// reset's wipe takes them down with the rest at the claim,
			// and makes them again.)
			for _, v := range volumes {
				if ok, err := volumeExists(ctx, toProject+"_"+v.Key); err != nil {
					return err
				} else if !ok {
					return fmt.Errorf("the child's volume %s_%s is missing: nothing copied", toProject, v.Key)
				}
			}
		}
		first, err := claimWrite(toBase)
		if err != nil {
			return err
		}
		if first && reset {
			if err := wipeChild(ctx); err != nil {
				return err
			}
		}
		// The sync's writes into the child: what its holder ends.
		write := newContainer("sync", toProject, syncID, remote.SyncTask(syncID))
		shares = shareable(src, childMnt, shares)
		shared := map[string]string{}
		// The first that will not clone says so for all, and the rest are
		// rsynced too, without a try.
		share := func(c container, from, into, what string) bool {
			ok, cloneless := shareInto(ctx, c, from, into, what, m)
			if cloneless {
				report.Info("no reflinks between the parent's data and the child's: " + cli.DataCopyReflinkLabel + " rsynced as any")
				shares = nil
			}
			return ok
		}
		for i, d := range present {
			if shares[d] {
				if share(write.with(fmt.Sprintf("-share-%d", i)), filepath.Join(src.mnt, d), filepath.Join(childMnt, d), "mnt/"+d) {
					if o := owners[d]; o != "" {
						shared[d] = o
					}
					continue
				}
			}
			// An owned entry's files all go to its owner (--chown); any other's by the map,
			// rsync refusing the two together.
			opts := m.RsyncArgs()
			if o := owners[d]; o != "" {
				opts = []string{"--chown=" + o}
			}
			if err := rsyncEntry(ctx, write.with(fmt.Sprintf("-rsync-%d", i)), src.mnt, childMnt, d, slices.Contains(files, d), opts...); err != nil {
				return err
			}
		}
		for i, v := range volumes {
			if shares[v.Key] && share(write.with(fmt.Sprintf("-share-v%d", i)), v.Name, toProject+"_"+v.Key, "the volume "+v.Key) {
				continue
			}
			if err := rsyncVolume(ctx, write.with(fmt.Sprintf("-rsync-v%d", i)), v.Name+":/src/"+v.Key+":ro", toProject+"_"+v.Key+":/dst/"+v.Key, v.Key, m.RsyncArgs()...); err != nil {
				return err
			}
		}
		// A clone keeps the parent's owners, mapped by its script: an owned
		// entry's own, as the rsync's --chown gives them.
		if err := ownMnt(ctx, childMnt, shared, write.with("-owners")); err != nil {
			return err
		}
		if last {
			return recordWrite(toBase, remote.DoneLine(syncID))
		}
		return nil
	}

	// A daemon an earlier push left (its devopsy killed outright) goes:
	// this push holds the parent's sync lock, so no other is serving.
	if err := removeLeft(parent, remote.TaskSource); err != nil {
		return err
	}
	daemon := append(append([]string{"run", "--rm", "-d", "--network", "none"}, newContainer("sync", parent, syncID+"-daemon", remote.TaskSource).runArgs()...), "-v", src.mnt+":/mnt:ro")
	var keys []string
	for _, v := range volumes {
		daemon = append(daemon, "-v", v.Name+":/vol/"+v.Key+":ro")
		keys = append(keys, v.Key)
	}
	// With no network and no password: it serves each session over docker exec
	// (daemonServe), and nothing else reaches it.
	start := append(daemon, "-e", "RSYNCD_CONF="+rsyncdConf(present, files, keys), remote.UtilImage,
		"sh", "-c", rsyncDaemonScript)
	trace(append([]string{"docker"}, start...))
	startCmd := exec.CommandContext(ctx, "docker", start...)
	startCmd.Stderr = errOut
	out, err := startCmd.Output()
	id := strings.TrimSpace(string(out))
	if err != nil || id == "" {
		return fmt.Errorf("starting the rsync daemon: %v", err)
	}
	// Removed whatever happens, an interrupt included (ctx is cancelled
	// then: not this).
	defer func() {
		trace([]string{"docker", "rm", "-f", id})
		cmd := exec.Command("docker", "rm", "-f", id)
		cmd.Stderr = errOut // stdout: the id again
		_ = cmd.Run()
	}()
	// Its settings are written last: a listing of its modules proves them there.
	ready := false
	for i := 0; i < 50 && !ready; i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		c, err := daemonListing(ctx, id)
		if err != nil {
			return err
		}
		out, _ := c.Output()
		c.Stdin.(*os.File).Close()
		if ready = bytes.Contains(out, []byte("@RSYNCD: EXIT")); !ready {
			time.Sleep(100 * time.Millisecond)
		}
	}
	if !ready {
		return fmt.Errorf("the rsync daemon did not answer in 5 seconds")
	}
	// One session per entry and volume: the child's rsync and this daemon at its two ends.
	var items []syncReceive
	for _, d := range present {
		items = append(items, syncReceive{Entry: d, File: slices.Contains(files, d)})
	}
	for _, k := range keys {
		items = append(items, syncReceive{Volume: k})
	}
	items[len(items)-1].Last = last
	for _, it := range items {
		if err := receiveSession(ctx, to, id, it); err != nil {
			return err
		}
	}
	return nil
}

// receiveSession is one receive on the child at to, the session's stdout into the daemon's
// stdin and the daemon's stdout into the session's stdin, through pipes: nothing of devopsy's
// writes to either, and either end's exit ends the other's input.
func receiveSession(ctx context.Context, to, id string, it syncReceive) error {
	ssh := remote.SSHCommandContext(ctx, childSSHArgs(to, syncRequest{Receive: &it}, "ClearAllForwardings=yes")...)
	serve := daemonServe(ctx, id)
	toDaemon, fromSSH, err := os.Pipe()
	if err != nil {
		return err
	}
	toSSH, fromDaemon, err := os.Pipe()
	if err != nil {
		toDaemon.Close()
		fromSSH.Close()
		return err
	}
	ssh.Stdin, ssh.Stdout, ssh.Stderr = toSSH, fromSSH, childErr()
	serve.Stdin, serve.Stdout, serve.Stderr = toDaemon, fromDaemon, errOut
	startErr := ssh.Start()
	if startErr == nil {
		if startErr = serve.Start(); startErr != nil {
			_ = ssh.Process.Kill()
			_ = ssh.Wait()
		}
	}
	for _, f := range []*os.File{toDaemon, fromSSH, toSSH, fromDaemon} {
		f.Close()
	}
	if startErr != nil {
		return startErr
	}
	err = ssh.Wait()
	if serr := serve.Wait(); err == nil && serr != nil && ctx.Err() == nil {
		err = fmt.Errorf("the rsync daemon: %w", serr)
	}
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		// The child's side says which entry when rsync fails; cut by the session's end,
		// it says nothing.
		report.Info("the copy into " + to + " was cut: an entry " + remote.HalfCopiedNotice)
		return interrupted(ctx, err)
	}
	return fmt.Errorf("copying into %s: %w", to, err)
}

// daemonServe is a sync's daemon serving one connection on the command's stdin and stdout.
func daemonServe(ctx context.Context, id string) *exec.Cmd {
	return exec.CommandContext(ctx, "docker", append([]string{"exec", "-i", id}, door.DaemonServe...)...)
}

// daemonListing asks a sync's daemon for its modules, which proves its settings there. Its
// request sits in a pipe filled before it starts: written by devopsy after, to a docker exec
// that ended first, it would raise SIGPIPE, which the push takes for its session's end.
func daemonListing(ctx context.Context, id string) (*exec.Cmd, error) {
	in, err := filledPipe("@RSYNCD: 31.0\n\n")
	if err != nil {
		return nil, err
	}
	c := daemonServe(ctx, id)
	c.Stdin = in
	return c, nil
}

// cleanEnvKeys are what the child's devopsy gets of the parent's
// environment on the same server: the machine's, the sync's addresses
// and arguments, SyncWatchEnv (for the child's import) and the operator's
// command, passed on, never the project's. The
// caller's environment wins over a project's .env, so the parent's
// secrets and compose project must not reach the child's commands.
var cleanEnvKeys = regexp.MustCompile(`^(PATH|HOME|USER|LOGNAME|LANG|LC_[A-Z]+|TERM|TZ|DOCKER_[A-Z_]+|DEVOPSY_VERBOSE|DEVOPSY_HOME|XDG_CONFIG_HOME|` + remote.CommandEnv + `|` + remote.SyncFromTargetEnv + `|` + remote.SyncToTargetEnv + `|` + remote.SyncToTypedEnv + `|` + remote.SyncToHintEnv + `|` + remote.SyncWatchEnv + `|` + remote.HeartbeatEnv + `|` + remote.SyncIDEnv + `|` + remote.SyncResetEnv + `)=`)

// childInheritEnv is the child's pending inherited variables' file
// (remote.InheritPendingEnv), from the child's directory the push knows:
// what the holder sets for everything it runs on the child, set for
// --sync-exec too, never for the parent's own reads.
func childInheritEnv() (key, value string) {
	base := os.Getenv(remote.SyncToBaseEnv)
	if base == "" {
		return "", ""
	}
	return remote.InheritPendingEnv, remote.SyncInheritPath(base, os.Getenv(remote.SyncIDEnv))
}

func cleanEnv(projectName string) []string {
	var env []string
	for _, kv := range os.Environ() {
		if cleanEnvKeys.MatchString(kv) {
			env = append(env, kv)
		}
	}
	if k, v := childInheritEnv(); k != "" {
		env = append(env, k+"="+v)
	}
	for k, v := range childAddress(childTyped(), childHint(), projectName) {
		env = append(env, k+"="+v)
	}
	return append(env, "COMPOSE_PROJECT_NAME="+projectName)
}

// childTyped and childHint are a sync's child, in a sync's own processes, as typed and as a
// hint names it (remote.SyncToTypedEnv, SyncToHintEnv), else as the sync names it
// (SyncToTargetEnv: across servers, the key's), "" outside a sync.
func childTyped() string {
	return cmp.Or(os.Getenv(remote.SyncToTypedEnv), os.Getenv(remote.SyncToTargetEnv))
}

func childHint() string {
	return cmp.Or(os.Getenv(remote.SyncToHintEnv), os.Getenv(remote.SyncToTargetEnv))
}

// childAddress is the child's address for its devopsy's hints (remote.AddressEnv,
// HintAddressEnv), the ones the push has for it, typed and hint: the session the push runs in
// is the parent's, and its address would name the parent. name is the child's compose name.
func childAddress(typed, hint, name string) map[string]string {
	if !remote.IsAddress(typed) || !remote.IsAddress(hint) {
		return nil
	}
	return map[string]string{remote.AddressEnv: typed, remote.HintAddressEnv: hint, remote.EnvironmentEnv: name}
}

// runSyncExec implements the hidden --sync-exec <args>...: devopsy args
// in the child's current release, as its project, stdin, stdout and stderr
// through: the push's look at the child's services, and its imports.
// Across servers over SSH, a request with the sync's key; on the same one with a
// clean environment.
func runSyncExec(args []string, color bool) int {
	toDir, toProject, err := syncEnv(cli.SyncExecFlag)
	if err != nil {
		return fail(err.Error())
	}
	if len(args) == 0 {
		return usage(nil, cli.WordsError(cli.SyncExecFlag, args, "<devopsy arguments>..."))
	}
	if to := os.Getenv(remote.SyncToEnv); to != "" {
		remote.Verbose = cli.VerboseLevel(os.Getenv(cli.VerboseEnv)) > 0
		// Its streams, the child's server's words, are its callers' to mark (childErr): ssh
		// becomes this process, so a cancel's signal reaches it.
		sshArgs := childSSHArgs(to, syncRequest{Exec: args}, "ClearAllForwardings=yes")
		cmd := remote.SSHCommand(sshArgs...)
		err := syscall.Exec(cmd.Path, cmd.Args, os.Environ())
		return fail(err.Error())
	}
	self, err := os.Executable()
	if err != nil {
		return fail(err.Error())
	}
	if err := os.Chdir(path.Dir(toDir)); err != nil {
		return fail(err.Error())
	}
	env := cleanEnv(toProject)
	// The working directory as the shell names it, current and not the
	// release it points to: compose's bind paths go through current.
	env = append(env, "PWD="+path.Dir(toDir))
	trace(append([]string{"devopsy"}, args...))
	err = syscall.Exec(self, append([]string{"devopsy"}, args...), env)
	return fail(err.Error())
}

// runSyncServices implements the hidden --sync-services, in the child's
// current release (its holder, and the push through --sync-exec):
//   - prepare: settles an earlier sync's files, ends what an import a
//     killed devopsy left may still write (its mark), checks a stream
//     service has the import to receive it, runs the data capability's
//     prepare child, then stops the child side's set (cli.DataStops);
//   - finish go|abort|partial: what the copy did to the data (the
//     holder decides from remote.SyncStartedFile and SyncDoneFile): go,
//     complete, and abort, nothing written, start what the record holds
//     again and wait until it is healthy; partial, written in part,
//     leaves it down and marks the environment (remote.SyncIncompleteFile),
//     as abort does on one marked already; then finish child with the word;
//   - settle: a sync's files no holder decided on (it was killed): the
//     environment marked, finish child partial. Labels it cannot read
//     only warn: every activation runs it;
//   - import <service> [last]: the stream's spool into the service (the
//     capability's import), the spool removed whatever happens; with
//     last, the copy's last write, remote.SyncDoneFile once it went;
//   - end-import <service>: what an import of it killed outright left, ended
//     by its script, which lives on (importOnTarget);
//   - list: name, label (<method>+<stop word>), state and entries of mnt,
//     one service per line, then the service of an import's mark
//     (listMark).
func runSyncServices(cwd string, args []string, color bool) int {
	switch {
	case len(args) == 1 && (args[0] == "prepare" || args[0] == "list" || args[0] == "settle" || args[0] == "wipe"):
	case len(args) == 2 && args[0] == "prepare" && args[1] == "first":
	case len(args) == 2 && args[0] == "finish" && slices.Contains([]string{"go", "abort", "partial"}, args[1]):
	case len(args) == 2 && args[0] == "import":
	case len(args) == 3 && args[0] == "import" && args[2] == "last":
	case len(args) == 2 && args[0] == "end-import":
	default:
		// Each step's words, after it.
		steps := map[string][]string{"prepare": {"[first]"}, "finish": {"go|abort|partial"}, "settle": nil, "import": {"<service>", "[last]"}, "end-import": {"<service>"}, "list": nil, "wipe": nil}
		u := cli.UsageError{Flag: cli.SyncServicesFlag, Needs: "a step"}
		if len(args) > 0 {
			u.Word = args[0]
			if words, ok := steps[args[0]]; ok {
				u = cli.WordsError(cli.SyncServicesFlag, args, append(args[:1:1], words...)...)
			}
		}
		u.Usage = cli.SyncServicesFlag + " prepare [first] | finish go|abort|partial | settle | import <service> [last] | end-import <service> | list | wipe"
		return usage(nil, u)
	}
	projectDir, services, err := cli.SyncServices(cwd, os.Environ())
	if err != nil {
		if args[0] != "settle" {
			return failErr(err)
		}
		// What is down then is what the record says.
		report.Warn("settling with the record alone: "+err.Error(), report.Messages(err)[1:]...)
		if projectDir, err = cli.FindProjectDir(cwd); err != nil {
			return fail(err.Error())
		}
		services = nil
	}
	base := filepath.Dir(cwd)
	p := place{cwd: cwd, projectDir: projectDir, base: base}
	set := cli.DataStops(services, cli.SyncChild, "")
	// The hooks' DEVOPSY_DATA_STOP: the labels' set, but what the record
	// says is down at finish child partial and settle (recordHookEnv).
	env := dataHookEnv(services, cli.StoppedNames(set))
	switch args[0] {
	case "list":
		return childList(p, services)
	case "import":
		return syncImport(p, args[1], len(args) == 3, services, set, env)
	case "wipe":
		signal.Ignore(syscall.SIGPIPE, syscall.SIGHUP)
		if err := wipeData(p); err != nil {
			return fail(err.Error())
		}
		return 0
	case "end-import":
		signal.Ignore(syscall.SIGPIPE, syscall.SIGHUP, syscall.SIGINT)
		if _, err := importOnTarget(cwd, base, args[1], services); err != nil {
			return fail(err.Error())
		}
		return 0
	}
	// A session gone is no reason to die halfway: the holder restores
	// what this stopped.
	signal.Ignore(syscall.SIGPIPE, syscall.SIGHUP)
	switch args[0] {
	case "settle":
		return childSettle(p, services)
	case "prepare":
		return childPrepare(p, services, set, env, len(args) == 2)
	}
	return childFinish(p, services, set, env, args[1])
}

// place is where a sync's child-side word runs: its directory in the
// release (cwd), its project and the environment's directory, which stay
// the same for the whole command.
type place struct{ cwd, projectDir, base string }

// recordHookEnv is the hooks' environment with what the record says is down.
func recordHookEnv(cwd string, services []cli.SyncService) []string {
	rec, _ := readSyncRecord(cwd)
	return dataHookEnv(services, rec.stops)
}

// childList prints the child's services for the parent's push, and its mark.
func childList(p place, services []cli.SyncService) int {
	states, err := serviceStates(p.cwd)
	if err != nil {
		return fail(err.Error())
	}
	// Two owners on one entry would leave the parent to pick one.
	if _, err := cli.MntOwners(services); err != nil {
		return fail(err.Error())
	}
	m, err := ownMap(p.cwd)
	if err != nil {
		return fail("the child's own uids: " + err.Error())
	}
	mnt, _ := filepath.EvalSymlinks(filepath.Join(p.projectDir, "mnt"))
	fmt.Printf("%s\t%d\t%d\n", listUIDs, m.Env, m.Project)
	for _, s := range services {
		reflink := ""
		if s.Reflink {
			reflink = listReflink
		}
		kinds := ""
		if mnt != "" {
			kinds = listKinds(mnt, s)
		}
		fmt.Printf("%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", s.Name, syncListLabel(s), cmp.Or(states[s.Name], "none"), strings.Join(s.Dirs, " "), listOwners(s), strings.Join(cli.VolumeKeys(s.Volumes), " "), reflink, kinds)
	}
	if m := readMark(p.base); m.IsImport() {
		fmt.Printf("%s\t%s\n", listMark, m.From)
	} else if m.IsRestore() {
		// The services the snapshot holds data of, each line one: all
		// of it a sync must copy to clear the mark.
		mf, err := readManifest(filepath.Join(snapshotPathsOf(p.cwd).snaps, m.From))
		if err != nil {
			return fail("the snapshot a restore's mark names (" + m.From + "): " + err.Error())
		}
		for _, ms := range mf.services {
			fmt.Printf("%s\t%s\t%s\t%s\n", listRestore, ms.name, strings.Join(ms.entries, " "), strings.Join(ms.volumes, " "))
		}
	}
	return 0
}

// childSettle marks an environment whose sync's files no holder decided
// on: its data may be anything from untouched to complete, never
// finished by finish child go.
func childSettle(p place, services []cli.SyncService) int {
	// What a take killed outright left stopped starts again first,
	// unless the environment is marked.
	if err := settleStops(p.cwd, p.base); err != nil {
		return fail(err.Error())
	}
	// A gate left is a dead holder's (settle runs under the lock, before a
	// holder opens its own): gone, nothing claims it, and its sync's key
	// does nothing any more (--sync-child).
	gates, _ := filepath.Glob(filepath.Join(p.base, remote.SyncOpenPrefix+"*"))
	for _, g := range gates {
		_ = os.Remove(g)
	}
	started, taken := filepath.Join(p.base, remote.SyncStartedFile), filepath.Join(p.base, remote.SyncTakenFile)
	if !fileExists(started) && !fileExists(taken) {
		return 0
	}
	report.Info("an earlier sync into " + p.base + " left its files (its holder was killed before it was done): its data counts as a partial copy")
	code := 0
	// Taken first, as a holder deciding would: nothing appends any
	// more, and what its record names is ended before anything else.
	if fileExists(started) {
		_ = os.Rename(started, taken)
	}
	if err := endWriters(p.cwd, p.base, services); err != nil {
		code = fail(err.Error())
	}
	// A holder killed after marking it said why already; an import's
	// mark is replaced: the data is partly a sync's now.
	if err := markIncomplete(p.base, "", remote.IncompleteSettled, "a sync's holder ended before it decided: the data may be anything from untouched to complete", true); err != nil {
		code = fail(err.Error())
	}
	_ = os.Remove(taken)
	syncLeftovers(p.base)
	if err := runDataHook(context.Background(), p.cwd, p.projectDir, recordHookEnv(p.cwd, services), nil, nil, nil, "finish", "child", "partial"); err != nil {
		code = fail("the data capability's finish child partial: " + err.Error())
	}
	return code
}

// childPrepare readies the child for a copy, settling first; first says the
// release has nothing current. Whatever fails, finish abort restores only
// what it stopped.
func childPrepare(p place, services []cli.SyncService, set []cli.Stopped, env []string, first bool) int {
	if code := childSettle(p, services); code != 0 {
		return code
	}
	// The child refuses before anything stops anywhere: its holder
	// runs this before the parent's push starts.
	// The record first: whatever fails from here, finish abort then
	// restores only what this sync stopped. A child without any
	// container is on its first release, said in the record now:
	// imports create containers before finish looks.
	states, err := serviceStates(p.cwd)
	if err != nil {
		return fail(err.Error())
	}
	// A release with nothing current says so: a first one that
	// failed may have left containers (an import's).
	if err := startSyncState(p.cwd, len(states) == 0 || first); err != nil {
		return fail(err.Error())
	}
	// An import a killed devopsy left may still load: ended, and what
	// it stops recorded, before anything streams into it; a restore's
	// extracting containers likewise.
	if err := endMarkedWriters(p.cwd, p.base, services); err != nil {
		return fail(err.Error())
	}
	if streams, _ := cli.SyncCustomServices(services); len(streams) > 0 && !isExecutable(dataHookFile(p.projectDir, "import")) {
		return fail(fmt.Sprintf("%s labeled %s=%s: the child's release needs an executable .devopsy/capabilities/%s/import", strings.Join(streams, ", "), cli.DataCopyLabel, cli.CopyCustom, cli.DataCapability))
	}
	if err := runDataHook(context.Background(), p.cwd, p.projectDir, env, nil, nil, nil, "prepare", "child"); err != nil {
		return fail("the data capability's prepare child: " + err.Error())
	}
	// What depends on the child's data services and runs on during
	// the copy, unlabeled: named (the parent's labels say what is
	// copied, unknown here).
	var data []string
	for _, s := range services {
		if s.Copies() {
			data = append(data, s.Name)
		}
	}
	dependentNotices(p.cwd, services, data, set)
	// A link in the child's data making a bind source lead out of its
	// entry would have finish go refuse the copy, the parent stopped
	// for nothing: refused before anything stops (review), but under
	// --reset, whose wipe removes it. Which entries the copy replaces
	// is the parent's to say: one there is refused too, said.
	if os.Getenv(remote.SyncResetEnv) == "" {
		if err := cli.CheckLeavingBinds(services, nil, "the sync: nothing stopped, nothing copied", offer(report.Fix, "start it over from its parent (all its data goes, its shared/.env stays):", remote.Session{Address: childHint()}.On("--reset"), "start it over from its parent with --reset on the child (all its data goes, its shared/.env stays)")); err != nil {
			return failErr(err)
		}
	}
	// The volumes a copy writes into, made when missing (a first
	// release, a volume added since) as compose would: the parent's
	// rsync never makes one.
	if err := ensureVolumes(context.Background(), p.cwd, composeName(p.cwd), copiedVolumes(services), services); err != nil {
		return fail(err.Error())
	}
	if _, err := stopServices(p.cwd, set); err != nil {
		return fail(err.Error())
	}
	return 0
}

// childFinish ends the child's side of a sync on the holder's word (go, abort
// or partial).
func childFinish(p place, services []cli.SyncService, set []cli.Stopped, env []string, word string) int {
	code := 0
	incomplete := filepath.Join(p.base, remote.SyncIncompleteFile)
	if word == "abort" && fileExists(incomplete) {
		// Nothing written this time, but the data is an earlier sync's
		// partial copy still, or an import's.
		word = "partial"
	}
	hookEnv := env
	if word == "go" {
		// The copy may have brought a symbolic link that makes a bind
		// source lead out of its entry (the parent's data, a restored
		// snapshot's there): Docker would mount that of the host at the
		// services' start, so nothing starts, the copy kept as one whose
		// finish refused it (review: the data outlives the checks of
		// the release it was checked in).
		if _, now, err := cli.SyncServices(p.cwd, os.Environ()); err == nil {
			if lerr := cli.CheckLeavingBinds(now, nil, "the copy: nothing started"); lerr != nil {
				var bad []string
				for _, s := range now {
					bad = append(bad, s.LeavingBinds...)
				}
				code = fail("the copy brings a symbolic link out of its entry where a service bind-mounts: " + strings.Join(bad, ", ") + ": nothing started")
				why := "the copy completed, but brought a symbolic link out of its entry where a service bind-mounts (" + strings.Join(bad, ", ") + "), which Docker would mount from the host: nothing runs on the data until a sync without it completes"
				if err := markIncomplete(p.base, "", remote.IncompleteFinish, why, false); err != nil {
					fail(err.Error())
				}
				word, hookEnv = "partial", recordHookEnv(p.cwd, services)
			}
		}
	}
	switch word {
	case "go":
		// The copy carried the parent's owners, its volumes' roots included: theirs back,
		// before anything starts on them (a reset's too, after its copy). When that fails the
		// data stays marked and its services down, as a copy that did not complete leaves them.
		if err := ownProjectVolumes(context.Background(), p.cwd, newContainer("sync", composeName(p.cwd), "finish-owners", remote.SyncTask("finish"))); err != nil {
			code = fail(err.Error())
			if merr := markIncomplete(p.base, "", remote.IncompleteFinish, "the copy completed, but its volumes' roots could not be given to their owners: "+err.Error(), false); merr != nil {
				fail(merr.Error())
			}
			break
		}
		// Complete: whatever an earlier sync or import left is replaced.
		_ = os.Remove(incomplete)
		var written []string
		for _, s := range services {
			if s.Copy == cli.CopyVolumes {
				written = append(written, s.Name)
			}
		}
		if err := restoreServices(p.cwd, services, restoreOpts{create: true, recreate: true, fallback: cli.StoppedNames(set), written: written}); err != nil {
			code = fail(err.Error())
		}
	case "abort":
		// A first release's services are not created on empty data: it
		// does not go live.
		if err := restoreServices(p.cwd, services, restoreOpts{fallback: cli.StoppedNames(set)}); err != nil {
			code = fail(err.Error())
		}
	case "partial":
		// Whatever may still write into the data ends first.
		if err := endWriters(p.cwd, p.base, services); err != nil {
			code = fail(err.Error())
		}
		// The holder marked it already, saying why, when the copy wrote;
		// when it wrote nothing the mark stays as it was, an import's too,
		// and what this sync stopped comes back: only what was down
		// before stays down.
		if readMark(p.base) == nil {
			if err := markIncomplete(p.base, "", remote.IncompleteCopy, "the copy did not complete", false); err != nil {
				code = fail(err.Error())
			}
		}
		if !fileExists(filepath.Join(p.base, remote.SyncTakenFile)) {
			if err := restoreOwnStops(p.cwd); err != nil {
				code = fail(err.Error())
			}
		}
		// A reset cut in its wipe took every container: nothing stays down that it stopped.
		if rec, _ := readSyncRecord(p.cwd); len(rec.stops) > 0 && !fileExists(filepath.Join(p.base, remote.SyncWipingFile)) {
			verb := " stays down"
			if len(rec.stops) > 1 {
				verb = " stay down"
			}
			report.Info(report.JoinAnd(rec.stops) + verb + ": the data is partial until a sync completes")
			restartAlwaysNotice(services, rec.stops)
		}
		hookEnv = recordHookEnv(p.cwd, services)
	}
	// Whatever the word: this sync's imports took their spools.
	syncLeftovers(p.base)
	if err := runDataHook(context.Background(), p.cwd, p.projectDir, hookEnv, nil, nil, nil, "finish", "child", word); err != nil {
		code = fail("the data capability's finish child " + word + ": " + err.Error())
		// A sync completes with its finish: until one does, nothing runs
		// on what it left (the hook says what stays up).
		if word == "go" {
			why := "the copy completed, but the project's data capability refused it: finish child go failed (" + err.Error() + "); a sync completes only once its finish accepts the copy, and nothing runs on the data until one does"
			if err := markIncomplete(p.base, "", remote.IncompleteFinish, why, false); err != nil {
				fail(err.Error())
			}
		}
	} else if word == "go" {
		// What --status says is the last sync (remote.SyncedFile).
		where := "other"
		if os.Getenv(remote.SyncSameServerEnv) != "" {
			where = "same"
		}
		line := time.Now().UTC().Format("2006-01-02 15:04:05") + "\t" + os.Getenv(remote.SyncFromTargetEnv) + "\t" + where + "\n"
		if err := os.WriteFile(filepath.Join(p.base, remote.SyncedFile), []byte(line), 0o644); err != nil {
			report.Warn("could not record the sync for --status: " + err.Error())
		}
	}
	return code
}

func fileExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// wipeChild runs the child's --sync-services wipe on this server
// (--sync-exec), right after a reset's first claim.
func wipeChild(ctx context.Context) error {
	self, err := os.Executable()
	if err != nil {
		self = "devopsy"
	}
	cmd := exec.CommandContext(ctx, self, cli.SyncExecFlag, cli.SyncServicesFlag, "wipe")
	cmd.Stdout, cmd.Stderr = childErr(), childErr()
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("wiping the child: %w: it holds a partial copy now", err)
	}
	return nil
}

// syncImport is --sync-services import <name>: the spool the parent's
// export wrote (complete: the push only calls this after the export
// exited 0) into the child's service, through the data capability's
// import. The service is brought up unless the child's side stops it
// (set). The spool goes whatever happens, an interrupt included.
func syncImport(p place, name string, last bool, services []cli.SyncService, set []cli.Stopped, env []string) (code int) {
	spool := remote.StreamSpool(p.base, name, os.Getenv(remote.SyncIDEnv))
	defer os.Remove(spool)
	ctx, stop := interruptible()
	defer stop()
	if os.Getenv(remote.SyncWatchEnv) != "" {
		ctx = watchSession(ctx)
	}
	s, ok := cli.SyncFind(services, name)
	if !ok || s.Copy != cli.CopyCustom {
		return fail(fmt.Sprintf("the child's %s is not labeled %s=%s: the parent's export of it has nowhere to go", name, cli.DataCopyLabel, cli.CopyCustom))
	}
	f, err := os.Open(spool)
	if err != nil {
		return fail(fmt.Sprintf("the spool for %s: %v", name, err))
	}
	defer f.Close()
	// A reset's first write wipes the child before anything is brought up
	// for this import.
	if os.Getenv(remote.SyncResetEnv) != "" {
		first, err := claimWrite(p.base)
		if err != nil {
			return fail(err.Error())
		}
		if first {
			// Recorded first, so a holder deciding meanwhile ends this
			// devopsy, which wipes.
			if err := recordWrite(p.base, remote.WriterLine(name, os.Getpid(), "none")); err != nil {
				return fail(err.Error())
			}
			if err := wipeData(p); err != nil {
				return fail(err.Error())
			}
		}
	}
	// What the service was before the sync brought it up: running, it is
	// recorded as the sync's to start again if a cut ends this import.
	was := ""
	if !slices.Contains(cli.StoppedNames(set), name) {
		// A first release (the record says so) keeps it up, for the
		// finish hook and the run step, unless it is in a profile that is
		// not up; otherwise one down before the sync goes down again.
		// A first release creates what the service needs, but what the
		// sync stopped (a retried one finds containers) stays down.
		rec, _ := readSyncRecord(p.cwd)
		down, state, err := upFor(ctx, p.cwd, name, rec.first && s.Active(composeProfiles(p.cwd)), !rec.first || len(rec.stops) > 0)
		if err != nil {
			code := fail(err.Error())
			if err := down(); err != nil {
				fail(err.Error())
			}
			return code
		}
		was = state
		defer func() {
			if err := down(); err != nil {
				code = fail(err.Error())
			}
		}()
	}
	// The service's data changes from here: claimed, and recorded, so a
	// holder that decides while this runs ends it (endWriters).
	if _, err := claimWrite(p.base); err != nil {
		return fail(err.Error())
	}
	if err := recordWrite(p.base, remote.WriterLine(name, os.Getpid(), was)); err != nil {
		return fail(err.Error())
	}
	if err := runDataHook(ctx, p.cwd, p.projectDir, env, f, nil, nil, "import", name); err != nil {
		code = fail("the data capability's import " + name + ": " + err.Error())
	} else if last {
		if err := recordWrite(p.base, remote.DoneLine(os.Getenv(remote.SyncIDEnv))); err != nil {
			code = fail(err.Error())
		}
	}
	return code
}

// wipeData takes the child at cwd (base its directory) down for a
// reset, right after the reset's first claim: what an import a killed
// devopsy left may still extract, every container of every profile and
// the named volumes, an older release's too, every entry of mnt emptied as root, every data
// service's history started over (images.Set.ResetLanding, its holds
// derived again); its shared/.env and
// its release, images included, stay. The record then says first
// release, nothing stopped: finish go creates the services with data
// and the child side's set, and the run step the rest.
func wipeData(p place) error {
	// The address as typed, the session's on this release, else the sync's.
	who := p.base
	if to := childTyped(); to != "" {
		who = "@" + to
	}
	report.Info("resetting " + who + ": every container and volume goes and mnt is emptied; its shared/.env stays")
	// From here to its end a cut leaves what only a reset completes.
	wiping := filepath.Join(p.base, remote.SyncWipingFile)
	if err := os.WriteFile(wiping, nil, 0o600); err != nil {
		return err
	}
	if err := removeLeft(composeName(p.cwd), remote.TaskImport); err != nil {
		return err
	}
	if err := composeDownProject(context.Background(), p.cwd, errOut, true, "--volumes", "--remove-orphans"); err != nil {
		return fmt.Errorf("docker compose down: %w", err)
	}
	// The sync's task, so a holder deciding meanwhile removes it
	// (endWriters): no write outlives its sync.
	id := os.Getenv(remote.SyncIDEnv)
	wipe := newContainer("sync", composeName(p.cwd), id+"-wipe", remote.SyncTask(id))
	if err := emptyMnt(context.Background(), p.projectDir, wipe); err != nil {
		return err
	}
	// The data is gone: every data service's history starts over, the
	// ones the copy writes nothing for included (the holder's sync-done
	// takes the copied ones over once the copy is complete). Under the
	// holder's release lock.
	set, err := copyImages(p.cwd)
	if err != nil {
		return err
	}
	if err := land(set, p.base, remote.ReleaseFile(p.projectDir, ""), set.ResetLanding()); err != nil {
		return fmt.Errorf("the data is wiped, but %w", err)
	}
	// Its owned entries back, as a release left them: finish go creates
	// the services with data, and a stream's import brings its service
	// up, on entries Docker would otherwise make root's. Its volumes
	// too, for the rsync to write into.
	owned, err := projectOwners(p.cwd)
	c := newContainer("sync", composeName(p.cwd), id+"-owners", remote.SyncTask(id))
	if err == nil {
		err = ownMnt(context.Background(), owned.mnt, owned.entries, c)
	}
	if err == nil {
		err = ensureVolumes(context.Background(), p.cwd, composeName(p.cwd), copiedVolumes(owned.services), owned.services)
	}
	if err == nil {
		err = ownVolumes(context.Background(), p.cwd, composeName(p.cwd), owned.volumes, owned.services, c)
	}
	if err != nil {
		return err
	}
	rec, _ := readSyncRecord(p.cwd)
	rec.first, rec.stops, rec.own, rec.snaps = true, nil, nil, nil
	if err := rec.write(p.cwd); err != nil {
		return err
	}
	return os.Remove(wiping)
}

// syncLeftovers removes what earlier syncs left in base, as a finish or
// a settle of a killed holder does (both under the release lock): every
// stream's spool, dump-sized (another sync's push starts only once its
// holder holds the lock, so none is being written), and the pending
// inherited variables older than any wait for the lock (one may be
// fresh: written before its holder waits).
func syncLeftovers(base string) {
	spools, _ := filepath.Glob(filepath.Join(base, remote.StreamSpoolPrefix+"*"))
	for _, f := range spools {
		_ = os.Remove(f)
	}
	pendings, _ := filepath.Glob(filepath.Join(base, remote.SyncInheritPrefix+"*"))
	for _, f := range pendings {
		if fi, err := os.Stat(f); err == nil && time.Since(fi.ModTime()) > staleInherit {
			_ = os.Remove(f)
		}
	}
}
