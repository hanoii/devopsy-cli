package main

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// parentVars is what a child takes from its parent's server
// (remote.ParentReadScript): levels, the parent's variables by level
// (shared, inherit, instance, project) as its own devopsy loads them,
// for the keys its inherit: names.
type parentVars struct {
	levels map[string]map[string]string
}

// readParent reads p's parentVars in one session: it runs p's devopsy,
// env capability included, and needs its current release.
func readParent(ctx context.Context, p *remote.Target) (parentVars, error) {
	var out bytes.Buffer
	// A parent out of reach fails in seconds (SSHOptions' connect
	// timeout).
	var seen atomic.Bool
	code, err := remote.Call{Target: p, Script: remote.ParentReadScript(p), Stdin: bytes.NewReader(nil), Stdout: &out, ErrorSeen: &seen}.Run(ctx)
	if err != nil {
		return parentVars{}, err
	}
	if code != 0 {
		return parentVars{}, sessionFailed(seen.Load(), fmt.Sprintf("could not read the variables of @%s (%d)", targetRef(p), code))
	}
	levels, err := traceLevels(out.String())
	if err != nil {
		return parentVars{}, fmt.Errorf("the variables of @%s: %w", targetRef(p), err)
	}
	return parentVars{levels: levels}, nil
}

// traceLevels is a parent's --env-trace by level: shared, inherit,
// instance and project, each value as its loader interpolated it.
func traceLevels(trace string) (map[string]map[string]string, error) {
	t, err := cli.ParseEnvTrace([]byte(strings.TrimSpace(trace)))
	if err != nil {
		return nil, err
	}
	names := map[string]string{cli.LevelEnv: "shared", cli.LevelInherit: "inherit", cli.LevelInstance: "instance", cli.LevelProject: "project"}
	levels := map[string]map[string]string{}
	for _, v := range t.Vars {
		for _, d := range v.Defs {
			l, ok := names[d.Level]
			if !ok {
				continue
			}
			if levels[l] == nil {
				levels[l] = map[string]string{}
			}
			if _, ok := levels[l][v.Name]; !ok {
				levels[l][v.Name] = string(d.Value)
			}
		}
	}
	return levels, nil
}

// inheritVars writes what a child gets from its parent's server, from
// one read of its files (parentLevels): the keys the parent's current
// release's inherit: names and the child's release takes (job.inherit,
// never the checkout's names for the parent: a checkout could otherwise
// take any of the parent's variables into a child), each
// from the nearest of its shared/.env, its inherit.env (what it inherited
// itself, down a chain) and its instance's and project's .env, as the
// child's shared/inherit.env: the whole file, so a resync replaces it.
// With pending (a re-sync), into the child's remote.SyncInheritPending
// instead, before the holder prepares: the sync reads its labels and
// everything else from it, and moves it into place on go, so a failed
// copy changes nothing. The child's own shared/.env wins over it, and a
// key set there too is named. A key the parent does not set is reported,
// never written. Values travel over SSH's stdin, and only names are
// printed.
func inheritVars(ctx context.Context, job *syncJob, rlog *releaseLog, pending bool, cut cutWords) error {
	c, p := job.child, job.parent
	log := report.Default().Tee(rlog.Line)
	// The parent's values, when it passes any on.
	var read parentVars
	if len(job.inherit) > 0 {
		var err error
		if read, err = readParent(ctx, p); err != nil {
			return err
		}
	}
	// The inherited variables pending on a re-sync (a first release's are
	// kept whatever happens: the next release is a first one again).
	pendingID := ""
	if pending {
		pendingID = job.id
	}

	// Nearest first, as the parent's devopsy read them (its values); the child's server keeps
	// the keys its release takes. Written even empty: what the child inherited before goes, and
	// the write says what the child takes.
	var lines strings.Builder
	set := map[string]bool{}
	for _, k := range job.inherit {
		if v, ok := nearestValue(read.levels, k); ok {
			if err := inheritable(k, v); err != nil {
				return fmt.Errorf("@%s: %w", targetRef(p), err)
			}
			lines.WriteString(cli.DotenvLine(k, v) + "\n")
			set[k] = true
		}
	}
	var takes []string
	if job.takesKnown {
		takes = append([]string{}, job.takes...)
	}
	var res bytes.Buffer
	// Gated: the variables go once the child holds its release lock.
	code, said, err := gatedSession(c, remote.InheritWriteScript(c, takes, pendingID), strings.NewReader(remote.GatedInput(lines.String())), &res, cut)
	switch {
	case err != nil:
		return err
	case code == remote.LockGaveUpExit:
		// Its wait for the child's lock gave up, nothing changed: the first wait of every sync,
		// whose exit says to run it again.
		return &cli.ExitError{Code: code, Err: sessionFailed(said, fmt.Sprintf("could not write @%s's inherited variables (%d)", targetRef(c), code))}
	case code != 0:
		return sessionFailed(said, fmt.Sprintf("could not write @%s's inherited variables (%d)", targetRef(c), code))
	}
	takes, shadowed := remote.ParseInheritWritten(res.String())
	job.take(takes)
	var keys, unset []string
	for _, k := range job.inherit {
		if set[k] {
			keys = append(keys, k)
		} else {
			unset = append(unset, k)
		}
	}
	job.inherit = keys
	switch {
	case len(keys) > 0 && pending:
		log.Info(fmt.Sprintf("inherited %s from @%s for @%s's sync (its shared/%s once the copy is in)", strings.Join(keys, ", "), targetRef(p), targetRef(c), remote.InheritFile))
	case len(keys) > 0:
		log.Info(fmt.Sprintf("inherited %s from @%s into @%s's shared/%s", strings.Join(keys, ", "), targetRef(p), targetRef(c), remote.InheritFile))
	}
	job.sayNotInherited(log, unset)
	if len(shadowed) > 0 {
		log.Say(report.WarnLevel, fmt.Sprintf("@%s's own shared .env also sets %s, which wins there", targetRef(c), strings.Join(shadowed, ", ")), nil, report.Hint("to inherit it:", "devopsy @"+targetRef(c)+" --vars unset "+strings.Join(shadowed, " ")))
	}
	return nil
}

// runInherit implements devopsy @<child> --inherit: the parent's inherited
// variables into the child, nothing copied, no run step.
func runInherit(t *remote.Target, projectName string, args []string) int {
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
	// The parent's names; the child's current release is the write's to check, which reads
	// what it takes there.
	var out bytes.Buffer
	code, err := remote.Call{Target: p, Script: remote.ParentInheritScript(p), Stdin: bytes.NewReader(nil), Stdout: &out}.Run(context.Background())
	if err != nil {
		return failErr(err)
	}
	if code != 0 {
		return fail(fmt.Sprintf("could not check @%s (%d)", targetRef(p), code))
	}
	if !remote.ParseCurrent(out.String()).Current {
		return fail(fmt.Sprintf("@%s (%s:%s) has no current release: release it first", targetRef(p), p.Host, p.Path))
	}
	job.inherit = remote.ParseInherit(out.String())
	rlog := newReleaseLog("inherit", t)
	cut := cutWords{nothing: "nothing inherited", left: "its inherited variables are its parent's or as they were"}
	if err := inheritVars(context.Background(), job, rlog, false, cut); err != nil {
		return failInherit(err, cut)
	}
	if len(job.inherit) == 0 {
		// Nothing inherited now: what was went, as a sync replaces the file.
		report.Warn(fmt.Sprintf("@%s inherits nothing from @%s now, so its shared/%s is empty now", targetRef(t), targetRef(p), remote.InheritFile))
		return 0
	}
	// What applies them, as --vars set says it.
	var hint bytes.Buffer
	if code, err := (remote.Call{Target: t, Script: remote.VarsHintScript(t), Stdin: bytes.NewReader(nil), Stdout: &hint}).Run(context.Background()); err == nil && code == 0 {
		_, applied := remote.ParseVarsApplied(hint.String())
		sayApplied(t, nil, "inherited into "+varsScope(t, nil), cli.Edit{File: ".env"}, applied)
	}
	return 0
}
