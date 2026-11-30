package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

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
	// from: the parent is a --from's address, fromAddr as typed.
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

// sayTaken names what the child does not inherit for its release's choice: the keys the parent
// passes on that the child's release does not take, and those it takes that the parent's
// release does not pass on.
func (job *syncJob) sayTaken(log *report.Logger) {
	c, p := job.child, job.parent
	if len(job.untaken) > 0 {
		log.Info(fmt.Sprintf("not inherited, @%s's release does not take them: %s (%s's inherit: in its config)", targetRef(c), strings.Join(job.untaken, ", "), c.Parent))
	}
	if len(job.unpassed) > 0 {
		log.Info(fmt.Sprintf("not inherited, @%s's current release does not pass them on: %s (its inherit:)", targetRef(p), strings.Join(job.unpassed, ", ")))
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
	for _, l := range []string{"shared", "inherit", "instance", "project"} {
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
func (job *syncJob) checkInherited() error {
	if job.inheritFrom() == nil || len(job.inherited) == 0 {
		return nil
	}
	read, err := readParent(context.Background(), job.parent)
	if err != nil {
		return err
	}
	job.read = &read
	return job.inheritLost()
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
	code, err := remote.Call{Target: p, Script: check, Stdin: bytes.NewReader(nil), Stdout: &out}.Run(context.Background())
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
	// streams are read here, not in Call.Run.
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
		code, err := remote.Call{Target: job.child, Script: remote.HeartbeatLine() + script, Stdin: r, Stdout: out, Stderr: mwErr, Log: rlog, Beat: w, NoInterrupt: true}.Run(holderCtx)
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
		go func() { pushed <- runPush(ctx, job, base, hostKeys, rlog) }()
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
func runPush(ctx context.Context, job *syncJob, base, hostKeys string, rlog *releaseLog) int {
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
	// The push relays the child's rows (childErr): its stream keeps their marks.
	code, err := remote.Call{Target: p, Script: remote.PushScript(p, job.parentName, env), Stdin: r, Log: rlog,
		Relay: remote.RelayName(job.child.Address), NoInterrupt: true}.Run(ctx)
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
func runSync(t *remote.Target, projectDir string, projectEnv func(string) (string, bool), projectName string, reset bool, args []string) int {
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
		if code, err := (remote.Call{Target: t, Script: remote.CurrentExistsScript(t, nil), Stdin: bytes.NewReader(nil), Stdout: &out}).Run(context.Background()); err != nil || code != 0 {
			return failErr(cmp.Or(err, fmt.Errorf("could not check @%s (%d)", targetRef(t), code)))
		}
		job.inherited = remote.ParseCurrent(out.String()).Inherited
		if err := job.checkInherited(); err != nil {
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
	if err := inheritVars(context.Background(), job, rlog, true); err != nil {
		log.Fail(fmt.Errorf("inherit: %w: nothing synced", err))
		return 1
	}
	o := job.sameServer(&remote.SyncOptions{From: p.Address, Inherit: len(job.inherit) > 0, ID: job.id, Images: job.images, Reset: reset, NoInherit: len(job.inherit) == 0, Again: job.again(flag), FromOther: job.inheritFrom()})
	// --accept-image lets the child's images through the check against the
	// parent's data (img sync-check), as it does a release's.
	code := runSyncSession(job, imagesAccept(accept)+remote.HolderScript(t, projectName, o, len(remote.StepArgs(t.Release.Run)) > 0), false, rlog)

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
