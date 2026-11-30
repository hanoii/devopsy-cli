package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/compose-spec/compose-go/v2/dotenv"

	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// parentVars is what a child takes from its parent's server
// (remote.ParentReadScript): levels, the parent's variables by level
// (shared, inherit, instance, project, parent) as its own devopsy loads
// them, for the keys its inherit: names, when read; and raw, its
// instance's and project's .env and its parent.env as written, for the
// child's copy.
type parentVars struct {
	levels map[string]map[string]string
	raw    map[string]string
}

// readParent reads p's parentVars in one session, its trace only when
// trace (a child inheriting keys: it runs p's devopsy, env capability
// included, and needs its current release).
func readParent(ctx context.Context, p *remote.Target, trace bool, alsoNeeds []string) (parentVars, error) {
	var out bytes.Buffer
	// A parent out of reach fails in seconds (SSHOptions' connect
	// timeout), never holding up what refreshes from it.
	code, err := remote.Call{Target: p, Script: remote.ParentReadScript(p, trace), Stdin: bytes.NewReader(nil), Stdout: &out, AlsoNeeds: alsoNeeds}.Run(ctx)
	if err != nil {
		return parentVars{}, err
	}
	if code != 0 {
		return parentVars{}, fmt.Errorf("could not read the variables of @%s (%d)", targetRef(p), code)
	}
	v := parentVars{raw: map[string]string{}}
	section := ""
	var content strings.Builder
	flush := func() error {
		switch section {
		case "":
		case "trace":
			levels, err := traceLevels(content.String())
			if err != nil {
				return fmt.Errorf("the variables of @%s: %w", targetRef(p), err)
			}
			v.levels = levels
		default:
			v.raw[section] = content.String()
		}
		content.Reset()
		return nil
	}
	for _, line := range strings.SplitAfter(out.String(), "\n") {
		if name, ok := strings.CutPrefix(strings.TrimSuffix(line, "\n"), remote.ParentReadSeparator); ok {
			if err := flush(); err != nil {
				return v, err
			}
			section = name
			continue
		}
		content.WriteString(line)
	}
	return v, flush()
}

// traceLevels is a parent's --env-trace by level: shared, inherit,
// instance, project and parent, each value as its loader interpolated it.
func traceLevels(trace string) (map[string]map[string]string, error) {
	t, err := cli.ParseEnvTrace([]byte(strings.TrimSpace(trace)))
	if err != nil {
		return nil, err
	}
	names := map[string]string{cli.LevelEnv: "shared", cli.LevelInherit: "inherit", cli.LevelInstance: "instance", cli.LevelProject: "project", cli.LevelParent: "parent"}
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

// copyText is a child's copy of its parent's server's levels, as
// written: each key's lines from the nearest of the parent's instance's
// .env, its project's and its own parent.env (as the parent reads them),
// nearest first, so a value referring to a nearer key finds it before
// it; never interpolated: the child reads them as it would read those
// files on its own server, ${...} against its own variables (nothing of
// the parent's shared/.env leaves through a reference: decided with the
// user, 2026-10-28). Comments and blank lines are left out, and so is a
// variable a tool reads from its own environment (remote.ToolVar), which
// the child's loader would leave out anyway. And the keys copied, and
// those left out, sorted.
func copyText(raw map[string]string) (text string, keys, left []string, err error) {
	var b strings.Builder
	seen, tools := map[string]bool{}, map[string]bool{}
	for _, l := range []string{"instance", "project", "parent"} {
		// A key a nearer file defines goes; within one file every line
		// stays, in order, so a key defined twice reads as compose reads
		// the file (the last wins, a reference between them the first).
		nearer := maps.Clone(seen)
		for _, c := range dotenvChunks(raw[l]) {
			if nearer[c.key] {
				continue
			}
			if remote.ToolVar(c.key) {
				tools[c.key] = true
				continue
			}
			seen[c.key] = true
			b.WriteString(c.text)
		}
	}
	text = b.String()
	// What the child's loader will parse: refused here rather than there,
	// whatever its ${...} need (they resolve on the child).
	if _, err := dotenv.UnmarshalWithLookup(text, func(string) (string, bool) { return "x", true }); err != nil {
		return "", nil, nil, fmt.Errorf("the parent's instance and project .env do not parse: %w", err)
	}
	return text, slices.Sorted(maps.Keys(seen)), slices.Sorted(maps.Keys(tools)), nil
}

// toolVarsLeft says what a copy of src's server's instance and project .env into c left out:
// names a tool reads from its own environment (remote.ToolVar).
func toolVarsLeft(c, src *remote.Target, names []string, log *report.Logger) {
	if len(names) > 0 {
		log.Warn(fmt.Sprintf("@%s's instance and project .env set %s, which tools on the host read themselves, never taken from another server: not copied into @%s", targetRef(src), report.JoinAnd(names), targetRef(c)),
			"set it on @"+targetRef(c)+"'s own server, if it needs it")
	}
}

// envChunk is one key's lines of a .env, as written.
type envChunk struct{ key, text string }

// dotenvLine is a .env line that defines a key: compose's KEY=value or
// KEY: value, maybe after export, the key of whatever compose's parser
// takes (letters and digits of any script, _ . - [ ]); the value after
// the separator.
var dotenvLine = regexp.MustCompile(`^[ \t]*(?:export[ \t]+)?([\p{L}\p{N}_.\-\[\]]+)[ \t]*[=:][ \t]*(.*)$`)

// dotenvChunks splits a .env into its keys' lines, in order: a quoted
// value goes on until its quote closes (as --vars' edit reads one,
// varsEdit), comments and blank lines outside values are left out.
func dotenvChunks(text string) []envChunk {
	var chunks []envChunk
	quote := byte(0)
	for _, line := range strings.SplitAfter(text, "\n") {
		if line == "" {
			continue
		}
		if !strings.HasSuffix(line, "\n") {
			line += "\n"
		}
		if quote != 0 {
			chunks[len(chunks)-1].text += line
			if closesQuote(strings.TrimSuffix(line, "\n"), quote) {
				quote = 0
			}
			continue
		}
		m := dotenvLine.FindStringSubmatch(strings.TrimSuffix(line, "\n"))
		if m == nil {
			continue
		}
		chunks = append(chunks, envChunk{key: m[1], text: line})
		if v := m[2]; v != "" && (v[0] == '"' || v[0] == '\'') && !closesQuote(v[1:], v[0]) {
			quote = v[0]
		}
	}
	return chunks
}

// closesQuote reports whether s holds q unescaped, which ends a quoted
// value (varsEdit's closes).
func closesQuote(s string, q byte) bool {
	s = strings.ReplaceAll(s, `\\`, "")
	s = strings.ReplaceAll(s, `\`+string(q), "")
	return strings.IndexByte(s, q) >= 0
}

// writeParentEnv writes c's remote.ParentEnvFile from read, the raw
// files of src, a parent on another server (copyText), under a header
// naming ref, the copy's reference (from: a --from's, as typed). With
// pendingID, a sync's: into its pending copy, moved into place once the
// copy is in. A secret (config.yaml's secrets:) new in the copy is named:
// a value that must stay on the parent's server belongs in its
// environment's shared/.env, which only inherit: copies, key by key.
func writeParentEnv(ctx context.Context, c, src *remote.Target, ref string, read parentVars, from bool, pendingID string, log *report.Logger) error {
	content, keys, left, err := copyContent(ref, read, from)
	if err != nil {
		return err
	}
	var res bytes.Buffer
	code, err := remote.Call{Target: c, Script: remote.ParentEnvWriteScript(c, pendingID), Stdin: strings.NewReader(remote.GatedInput(content)), Stdout: &res, Gate: true}.Run(ctx)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("could not write @%s's shared/%s (%d)", targetRef(c), remote.ParentEnvFile, code)
	}
	_, before := remote.ParseParentVarsWritten(res.String())
	saidCopied(c, src, keys, before, log)
	toolVarsLeft(c, src, left, log)
	return nil
}

// copyContent is c's remote.ParentEnvFile from read: its header naming
// ref, then copyText; and its keys.
func copyContent(ref string, read parentVars, from bool) (content string, keys, left []string, err error) {
	text, keys, left, err := copyText(read.raw)
	if err != nil {
		return "", nil, nil, err
	}
	return remote.ParentEnvHeader(ref, from) + "\n" + text, keys, left, nil
}

// saidCopied says what a copy wrote: how many keys, and the secrets
// (config.yaml's secrets:) new in it, by name (before: the copy's keys
// until then).
func saidCopied(c, src *remote.Target, keys, before []string, log *report.Logger) {
	// None copied, none said: on every sync from a parent with no such .env.
	if len(keys) > 0 {
		log.Info(fmt.Sprintf("copied %s of @%s's instance and project .env into @%s's shared/%s", plural(len(keys), "variable"), targetRef(src), targetRef(c), remote.ParentEnvFile))
	}
	var names []string
	if c.Project != nil {
		names = c.Project.Secrets
	}
	secrets := cli.NewSecrets(cli.NewEnv(nil), names)
	var fresh []string
	for _, k := range keys {
		if secrets.Named(k) && !slices.Contains(before, k) {
			fresh = append(fresh, k)
		}
	}
	if len(fresh) > 0 {
		log.Warn(fmt.Sprintf("@%s's shared/%s now holds %s (in secrets:), copied from @%s's server", targetRef(c), remote.ParentEnvFile, report.JoinAnd(fresh), targetRef(src)),
			"a value that must stay on that server belongs in its environment's shared/.env (--vars set), which only inherit: copies, key by key")
	}
}

// refreshParentEnv copies c's parent's server's instance and project
// levels again, for what changes c's variables without a sync (a release
// that does not sync, a reload, --inherit): from what its
// remote.ParentEnvFile names (a sync --from's address), else its parent,
// resolved as the operator names its server now. A parent on c's server:
// its own parent.env (down a chain), copied there, else none. A parent
// it cannot read is a warning, and the copy stays as it was: nothing of
// the child waits on it. A plain directory gets none. header is the
// copy's first line when a session of the caller's read it already
// (CurrentExistsScript: a release's check of the child), else read here.
func refreshParentEnv(ctx context.Context, c *remote.Target, projectDir string, projectEnv func(string) (string, bool), header *string, log *report.Logger) {
	var line string
	if header != nil {
		line = *header
	} else {
		var out bytes.Buffer
		code, err := remote.Call{Target: c, Script: remote.ParentEnvReadScript(c), Stdin: bytes.NewReader(nil), Stdout: &out}.Run(ctx)
		if err != nil || code != 0 {
			log.Warn(fmt.Sprintf("could not read @%s's shared/%s: its copy of its parent's variables stays as it was", targetRef(c), remote.ParentEnvFile))
			return
		}
		line = strings.TrimSpace(out.String())
	}
	if line == remote.ParentEnvPlain {
		return
	}
	var err error
	src := c.ParentTarget
	ref, from := remote.ParseParentEnvRef(line)
	if from {
		if src, err = remote.LoadTarget(projectDir, ref, projectEnv); err != nil {
			log.SayErr(report.WarnLevel, fmt.Errorf("@%s's shared/%s names %s, which does not resolve (%w): the copy stays as it was", targetRef(c), remote.ParentEnvFile, ref, err))
			return
		}
		// Recorded, not typed here: named as it resolves now.
		src.Typed = ""
	}
	if src == nil {
		return
	}
	// The configured parent's copy names it as resolved now.
	if !from {
		ref = src.Address
	}
	if sameHost(c.Host, src.Host) {
		code, err := remote.Call{Target: c, Script: remote.ParentEnvCopyScript(c, src.Path, remote.ParentEnvHeader(ref, from), from), Stdin: bytes.NewReader(nil), Stdout: io.Discard}.Run(ctx)
		if err != nil {
			log.SayErr(report.WarnLevel, fmt.Errorf("could not copy @%s's shared/%s into @%s's (%w): the copy stays as it was", targetRef(src), remote.ParentEnvFile, targetRef(c), err))
		} else if code != 0 {
			log.Warn(fmt.Sprintf("could not copy @%s's shared/%s into @%s's (%d): the copy stays as it was", targetRef(src), remote.ParentEnvFile, targetRef(c), code))
		}
		return
	}
	read, err := readParent(ctx, src, false, nil)
	if err != nil {
		log.SayErr(report.WarnLevel, fmt.Errorf("could not read @%s's variables (%w): @%s's copy of them stays as it was", targetRef(src), err, targetRef(c)))
		return
	}
	if err := writeParentEnv(ctx, c, src, ref, read, from, "", log); err != nil {
		log.SayErr(report.WarnLevel, fmt.Errorf("%w: the copy stays as it was", err))
	}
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
func inheritVars(ctx context.Context, job *syncJob, rlog *releaseLog, pending, copy bool) error {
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
		if read, err = readParent(ctx, p, len(job.inherit) > 0, nil); err != nil {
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
	code, err := remote.Call{Target: c, Script: remote.ParentVarsWriteScript(c, keys, pendingID, job.id, true, copy), Stdin: strings.NewReader(remote.GatedInput(lines.String())), Stdout: &res, Gate: true}.Run(ctx)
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
func runInherit(t *remote.Target, projectDir string, projectEnv func(string) (string, bool), projectName string, args []string) int {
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
		code, err := remote.Call{Target: x, Script: script, Stdin: bytes.NewReader(nil), Stdout: &out}.Run(context.Background())
		if err != nil {
			return failErr(err)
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
		code, err := remote.Call{Target: t, Script: remote.InheritWriteScript(t, nil, ""), Stdin: strings.NewReader(remote.GatedInput("")), Stdout: io.Discard, Gate: true}.Run(context.Background())
		if err != nil {
			return failErr(fmt.Errorf("could not empty @%s's shared/%s: %w", targetRef(t), remote.InheritFile, err))
		}
		if code != 0 {
			return fail(fmt.Sprintf("could not empty @%s's shared/%s (%d)", targetRef(t), remote.InheritFile, code))
		}
		report.Warn(fmt.Sprintf("@%s inherits nothing: no inherit: on %s in @%s's current release, so its shared/%s is empty now", targetRef(t), p.Name, targetRef(p), remote.InheritFile))
		return 0
	}
	if err := inheritVars(context.Background(), job, rlog, false, false); err != nil {
		return failErr(fmt.Errorf("inherit: %w", err))
	}
	// What applies them, as --vars set says it.
	var out bytes.Buffer
	if code, err := (remote.Call{Target: t, Script: remote.VarsHintScript(t), Stdin: bytes.NewReader(nil), Stdout: &out}).Run(context.Background()); err == nil && code == 0 {
		_, applied := remote.ParseVarsApplied(out.String())
		sayApplied(t, nil, "inherited into "+varsScope(t, nil), cli.Edit{File: ".env"}, applied)
	}
	return 0
}
