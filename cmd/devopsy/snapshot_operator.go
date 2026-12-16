package main

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/layout"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"golang.org/x/term"
)

// The operator's side of snapshots: --snapshot, --snapshots and --restore, and the words their
// sessions say.

// restoringUnder is a --no-code restore's line naming the release whose
// log the session's is appended to.
var restoringUnder = regexp.MustCompile(regexp.QuoteMeta(report.Prefix) + `restoring snapshot [0-9]{14}'s data under ([0-9]{14})`)

// restoreWords are what liveSession says of a restore: past its point
// of no return it writes the data on its own, a full restore before its
// switch. Before it, a full restore's release went live nowhere; a
// --no-code restore's data is as it was.
func restoreWords(t *remote.Target, noCode bool) liveWords {
	w := releaseWords(t, "restore")
	logs := remote.SeeHint(targetRef(t), "how it ends", "--log")
	w.goesOn = goesOnSays(t, "restore", "while it writes the data", logs)
	w.after.when, w.after.left = "past its point of no return", "the restore was writing the data there, or about to"
	w.hadGone = says("it was writing the data already, and went on", logs)
	w.at = sessionEnd{"as the restore was about to write the data", "the restore went on there or was cancelled", []report.Remedy{logs, remote.SeeHint(targetRef(t), "its state", "--status")}}
	if noCode {
		w.before = sessionEnd{"before the restore wrote anything", "its data there is as it was, and " + staysDown, []report.Remedy{remote.SeeHint(targetRef(t), "its state", "--status")}}
	}
	return w
}

// restoringAs is a restore's line naming the release it makes, whose log
// the session's is.
var restoringAs = regexp.MustCompile(regexp.QuoteMeta(report.Prefix) + `restoring snapshot [0-9]{14} as release ([0-9]{14})`)

// resolveSnapshot is the complete snapshot word names on t (pickSnapshot, whole and args as
// it takes them); else a failure said, and its code.
func resolveSnapshot(t *remote.Target, projectName, word, nothing string, whole bool, args []string) (string, int) {
	var out bytes.Buffer
	code, err := remote.Call{Target: t, Script: remote.SnapshotsScript(t, projectName), Stdin: bytes.NewReader(nil), Stdout: &out}.Run(context.Background())
	if err != nil || code != 0 {
		if err != nil {
			report.Fail(err)
		}
		return "", max(code, 1)
	}
	var ids []string
	for _, line := range strings.Split(out.String(), "\n") {
		if f := strings.Split(line, "\t"); len(f) >= 6 && f[5] == "" {
			ids = append(ids, f[0])
		}
	}
	id, err := pickSnapshot(t, ids, word, nothing, whole, args)
	if err != nil {
		report.Fail(err)
		return "", 1
	}
	return id, 0
}

// pickSnapshot is the snapshot of ids word names: its id, else the one it is the start of.
// whole (--yes, where nothing asks first and shows the id) takes the id whole only: a start
// (2026, every id's) would act on a snapshot no one saw named; its fix is the command typed,
// args after --snapshots, with the whole id. nothing is what does not happen.
func pickSnapshot(t *remote.Target, ids []string, word, nothing string, whole bool, args []string) (string, error) {
	var match []string
	for _, id := range ids {
		if id == word {
			return id, nil
		}
		if strings.HasPrefix(id, word) {
			match = append(match, id)
		}
	}
	switch {
	case len(match) == 0:
		return "", &report.Failure{Msg: fmt.Sprintf("@%s has no snapshot %s: %s", targetRef(t), word, nothing), Details: []string{"its snapshots: " + cmp.Or(strings.Join(ids, " "), "none")}}
	case len(match) > 1:
		return "", &report.Failure{Msg: fmt.Sprintf("%s starts several snapshots (%s): %s", word, strings.Join(match, " "), nothing)}
	case whole:
		again := slices.Clone(args)
		if i := slices.Index(again, word); i >= 0 {
			again[i] = match[0]
		}
		cmd := cmp.Or(commandWith(map[string]string{word: match[0]}), "devopsy @"+targetRef(t)+" --snapshots "+strings.Join(again, " "))
		return "", &report.Failure{Msg: fmt.Sprintf("%s is only the start of snapshot %s's id, and --yes takes a whole one: %s", word, match[0], nothing),
			Remedies: []report.Remedy{report.Fix("name it whole:", cmd)}}
	}
	return match[0], nil
}

// runRestore implements devopsy @<target> --snapshots restore <id>
// [--no-code] [--with-env] [--yes]: the snapshot's id resolved (a unique
// prefix, asked about), the environment's full name asked for, then the restore's one
// session, an activation's (liveSession), its log the new release's.
func runRestore(t *remote.Target, projectName string, args []string) int {
	var words, accept []string
	yes, noCode, withEnv := false, false, false
	for i := 0; i < len(args); i++ {
		switch a := args[i]; a {
		case "--yes", "-y":
			yes = true
		case "--no-code":
			noCode = true
		case "--with-env":
			withEnv = true
		case "--accept-image":
			// The services whose image the restore's check lets through
			// against the snapshot's data (remote.ImagesAcceptEnv).
			if valueMissing(args, i) {
				return usage(t, cli.UsageError{Flag: "--snapshots restore --accept-image", Needs: serviceList})
			}
			i++
			accept = acceptImage(accept, args[i])
		default:
			words = append(words, a)
		}
	}
	if len(words) != 2 {
		return usage(t, cli.WordsError("--snapshots", words, "restore", "<id>"))
	}
	if len(accept) > 0 && !noCode {
		// A full restore brings the data back with its code, images and
		// history: nothing is checked, so nothing to accept.
		return usage(t, cli.UsageError{Flag: "--snapshots restore", Word: "--accept-image", Details: []string{"--accept-image is for --no-code: a full restore brings the snapshot's code and images back with its data, and checks nothing"}})
	}
	id, code := resolveSnapshot(t, projectName, words[1], "nothing restored", yes, args)
	if code != 0 {
		return code
	}
	looked := ""
	what := "snapshot " + id + "'s data, code and the images that ran on them"
	if noCode {
		what = "snapshot " + id + "'s data and the images that ran on it, under its current release"
	}
	if withEnv {
		what += ", and its shared/.env"
	}
	if !yes {
		// What decides whether it will work, said while --with-env can still be added; the
		// restore then says no more of it what the look said: the snapshot's source and
		// its env's difference once the look said them, the rest once it completed.
		// Without a terminal the question refuses, and nothing is looked at.
		if atTerminal() {
			report.Info("looking at snapshot " + id + " before asking")
			code, err := (remote.Call{Target: t, Script: remote.RestoreLookScript(t, projectName, id, withEnv, noCode, false), Stdin: bytes.NewReader(nil), Stdout: io.Discard}).Run(context.Background())
			if err == nil && (code == 0 || code == remote.RestoreLookSaidExit) {
				looked = remote.RestoreSaidEnv + "=1; export " + remote.RestoreSaidEnv + "\n"
			}
			if err == nil && code == 0 {
				looked += remote.RestoreLookedEnv + "=1; export " + remote.RestoreLookedEnv + "\n"
			}
		} else {
			// The question refuses: where the snapshot comes from and what --with-env would
			// change are said first, the tars unread.
			_, _ = remote.Call{Target: t, Script: remote.RestoreLookScript(t, projectName, id, withEnv, noCode, true), Stdin: bytes.NewReader(nil), Stdout: io.Discard}.Run(context.Background())
		}
		how := ", as a new release"
		if noCode {
			how = ""
		}
		if err := typeToGoOn(fmt.Sprintf("this replaces @%s's data with %s%s (%s:%s): what it holds now goes", targetRef(t), what, how, t.Host, t.Path), nil, envWord(t), "nothing restored", false, yesFix(commandWith(map[string]string{words[1]: id}), false), report.Hint("a snapshot first keeps it:", "devopsy @"+targetRef(t)+" --snapshot")); err != nil {
			return failErr(err)
		}
	}
	rlog := newReleaseLog("restore", t)
	log := report.Default().Tee(rlog.Line)
	log.Info(fmt.Sprintf("restoring @%s (%s:%s) from snapshot %s", targetRef(t), t.Host, t.Path, id))
	opts := &remote.RestoreOptions{Snapshot: id, WithEnv: withEnv, By: remote.Whoami()}
	// An error of the server's that reached the operator is the restore's one; else its mark
	// says how it ended.
	outcome := func(code int) bool { return restoreOutcome(t, id, code, log) }
	if noCode {
		words := restoreWords(t, true)
		words.outcome = outcome
		code = liveSession(t, looked+imagesAccept(accept)+remote.RestoreDataScript(t, projectName, opts), rlog, log, words)
		rlog.save(t, "restore", code, "", restoringUnder, true)
		return code
	}
	full := restoreWords(t, false)
	full.outcome = outcome
	code = liveSession(t, looked+remote.RestoreScript(t, projectName, opts), rlog, log, full)
	rlog.save(t, "restore", code, "", restoringAs, false)
	return code
}

// restoreOutcome ends a failed restore of snapshot id on t (code its session's), no error of the
// server's having reached the operator, saying what it left when its mark is there, and where its
// ways out are, and whether it said so: the server's own lines, its error and ways out among them,
// may not have reached the operator (its output goes through a file on the disk a restore may
// have filled), and its mark is what decides.
func restoreOutcome(t *remote.Target, id string, code int, log *report.Logger) bool {
	if code == 130 {
		return false
	}
	var out bytes.Buffer
	if c, err := (remote.Call{Target: t, Script: remote.CurrentExistsScript(t, nil), Stdin: bytes.NewReader(nil), Stdout: &out}).Run(context.Background()); err != nil || c != 0 {
		return false
	}
	if mark := remote.ParseCurrent(out.String()).Mark; mark != nil && mark.IsRestore() && mark.From == id {
		log.Say(report.ErrorLevel, "the restore of snapshot "+id+" did not complete: what it stopped stays down, and @"+targetRef(t)+" is marked until a restore completes", nil,
			remote.SeeHint(targetRef(t), "what finishes it", "--status"))
		return true
	}
	return false
}

// snap is a snapshot as --snapshots lists it.
type snap struct{ id, kind, release, taken, size, state, copy string }

// snapshotsGrid lays out snaps as --snapshots lists them: a header, a
// row each, its size to the right and its state in capitals after, each
// cell quoted as it shows; in a box with borders.
func snapshotsGrid(snaps []snap, borders bool) *layout.Grid {
	g := &layout.Grid{Widths: layout.NewWidths().Right(4)}
	if borders {
		g.Border = layout.Box
	}
	g.Rows = append(g.Rows, layout.Row{Header: true, Cells: layout.Cells("SNAPSHOT", "KIND", "RELEASE", "TAKEN", "SIZE")})
	for _, s := range snaps {
		cells := []string{s.id, s.kind, s.release, s.taken, s.size, strings.ToUpper(s.state)}
		for i := range cells {
			cells[i] = report.Copyable(cells[i])
		}
		g.Rows = append(g.Rows, layout.Row{Cells: layout.Cells(cells...)})
	}
	return g
}

// runSnapshots implements devopsy @<target> --snapshots [remove
// <id>... [--yes]]: the snapshots there, or some removed.
func runSnapshots(t *remote.Target, projectName string, args []string) int {
	yes := false
	var borders bordersArg
	var words []string
	for i := 0; i < len(args); i++ {
		switch a := args[i]; a {
		case "--accept-image":
			// Its value is runRestore's.
			i++
		case "--yes", "-y":
			yes = true
		case "--borders", "--no-borders":
			if !borders.take(a) {
				return usage(t, cli.UsageError{Flag: "--snapshots " + borders.given, Word: a})
			}
		case "--no-code", "--with-env":
		default:
			if strings.HasPrefix(a, "-") {
				return usage(t, cli.UsageError{Flag: "--snapshots", Word: a})
			}
			words = append(words, a)
		}
	}
	// --borders and --no-borders draw the list alone: with a word that
	// acts, it is that word's to refuse; a word that is none is a usage
	// error as without.
	if borders.given != "" && len(words) > 0 {
		if !slices.Contains([]string{"restore", "remove", "export", "import"}, words[0]) {
			return usage(t, cli.UsageError{Flag: "--snapshots", Word: words[0]})
		}
		return usage(t, cli.UsageError{Flag: "--snapshots " + words[0], Word: borders.given})
	}
	if len(words) > 0 && words[0] == "restore" {
		return runRestore(t, projectName, args)
	}
	if len(words) > 0 && words[0] == "export" {
		if len(words) != 2 {
			return usage(t, cli.WordsError("--snapshots", words, "export", "<id>"))
		}
		if term.IsTerminal(int(os.Stdout.Fd())) {
			report.Error("--snapshots export writes the snapshot to stdout: redirect it (> snapshot.tar) or pipe it (| aws s3 cp - s3://...)")
			return 1
		}
		id, code := resolveSnapshot(t, projectName, words[1], "nothing exported", false, args)
		if code != 0 {
			return code
		}
		code, err := remote.Call{Target: t, Script: remote.SnapshotExportScript(t, id), Stdin: bytes.NewReader(nil), Stdout: os.Stdout}.Run(context.Background())
		if err != nil {
			return failErr(err)
		}
		if code == sshLost {
			report.Error(lostSays(t, "", "the export of snapshot "+id+" is incomplete"))
		}
		return code
	}
	if len(words) > 0 && words[0] == "import" {
		if len(words) != 1 {
			return usage(t, cli.WordsError("--snapshots", words, "import"))
		}
		if term.IsTerminal(int(os.Stdin.Fd())) {
			report.Error("--snapshots import reads a snapshot from stdin: < snapshot.tar, or a pipe (aws s3 cp s3://... - |)")
			return 1
		}
		// The server keeps a snapshot only once it read the whole tar.
		code, err := gatedSession(t, remote.SnapshotImportScript(t, projectName), os.Stdin, nil,
			cutWords{failed: "could not import the snapshot into @" + targetRef(t), nothing: "nothing imported", left: "the snapshot is imported only if the server got all of it", remedies: []report.Remedy{remote.SeeHint(targetRef(t), "whether it did", "--snapshots")}})
		if err != nil {
			return failErr(err)
		}
		return code
	}
	if len(words) > 0 && (words[0] != "remove" || len(words) == 1) {
		return usage(t, cli.WordsError("--snapshots", words, "remove", "<id>..."))
	}
	var out bytes.Buffer
	code, err := remote.Call{Target: t, Script: remote.SnapshotsScript(t, projectName), Stdin: bytes.NewReader(nil), Stdout: &out}.Run(context.Background())
	if err != nil {
		return failErr(err)
	}
	if code != 0 {
		return code
	}
	var snaps []snap
	mirrored := strings.Contains(out.String(), "mirror\tkept\n")
	// Lines one by one: a taken snapshot's state is empty, its line
	// ending in a tab.
	for _, line := range strings.Split(out.String(), "\n") {
		f := strings.Split(line, "\t")
		if len(f) < 6 {
			continue
		}
		n, _ := strconv.ParseInt(f[4], 10, 64)
		taken := f[3]
		if tm, err := time.Parse(time.RFC3339, f[3]); err == nil {
			taken = tm.UTC().Format("2006-01-02 15:04 UTC")
		}
		how := ""
		if len(f) > 6 {
			how = f[6]
		}
		snaps = append(snaps, snap{f[0], f[1], f[2], taken, size(n), f[5], how})
	}
	if len(words) == 0 {
		if len(snaps) == 0 {
			fmt.Println("no snapshots on @" + targetRef(t) + " (devopsy @" + targetRef(t) + " --snapshot takes one)")
			return 0
		}
		boxed, err := borders.on(os.Stdout)
		if err != nil {
			return failErr(err)
		}
		g := snapshotsGrid(snaps, boxed)
		g.MaxWidth = terminalWidth(os.Stdout)
		fmt.Print(g.String())
		// How the last take here copied: an imported snapshot says nothing
		// of that.
		last := ""
		for _, sn := range snaps {
			if sn.copy != "" {
				last = sn.copy
				break
			}
		}
		switch {
		case last == "reflink":
			fmt.Println("the last take cloned the data by reflinks: down for seconds")
		case mirrored:
			fmt.Println("a mirror of the data is kept beside them: a take is down only for what changed since its first pass")
		case last == "":
			// No take here said how it copied (none yet, or only imported ones).
			fmt.Println("no take here yet: the next one says how it copies the data")
		default:
			fmt.Println("no mirror: a take is down while its tars are written (snapshots: {mirror: true} keeps one, reflinks need none)")
		}
		return 0
	}
	// Every word resolved first: an exact id, else a unique prefix; one
	// that names none or several refuses them all.
	var ids, picked []string
	whole := map[string]string{}
	for _, s := range snaps {
		if s.state == "" {
			ids = append(ids, s.id)
		}
	}
	for _, w := range words[1:] {
		id, err := pickSnapshot(t, ids, w, "nothing removed", yes, args)
		if err != nil {
			return failErr(err)
		}
		whole[w] = id
		if !slices.Contains(picked, id) {
			picked = append(picked, id)
		}
	}
	if !yes {
		if !term.IsTerminal(int(os.Stdin.Fd())) {
			return failErr(&report.Failure{
				Msg:      "--snapshots remove asks first, and there is no terminal to ask at",
				Remedies: []report.Remedy{yesFix(cmp.Or(commandWith(whole), "devopsy @"+targetRef(t)+" --snapshots remove "+strings.Join(picked, " ")), false)},
			})
		}
		// Each named whole, with its kind and time: a start of an id picked it.
		var named []string
		for _, id := range picked {
			for _, sn := range snaps {
				if sn.id == id {
					named = append(named, id+" ("+sn.kind+", taken "+sn.taken+")")
				}
			}
		}
		what, it := "snapshot "+named[0], "it"
		if len(named) > 1 {
			what, it = "snapshots "+report.JoinAnd(named), "them"
		}
		report.Info(fmt.Sprintf("this removes %s from @%s (%s:%s), with the images no release or other snapshot holds", what, targetRef(t), t.Host, t.Path))
		if !report.Default().Confirm(stdinReader, "remove "+it+"?") {
			report.Error("nothing removed")
			return 1
		}
	}
	code, err = remote.Call{Target: t, Script: remote.SnapshotsRemoveScript(t, projectName, picked), Stdin: bytes.NewReader(nil), Stdout: os.Stdout}.Run(context.Background())
	if err != nil {
		return failErr(err)
	}
	return code
}

// takingSnapshot is the take's line naming the snapshot and the release
// it is taken in, whose log the session's is appended to.
var takingSnapshot = regexp.MustCompile(regexp.QuoteMeta(report.Prefix) + `taking snapshot [0-9]{14} of ([0-9]{14})`)

// runSnapshot implements devopsy @<target> --snapshot: the take's one
// session (remote.SnapshotScript), watched as an activation is
// (liveSession), its log appended to the current release's.
func runSnapshot(t *remote.Target, projectName string, args []string) int {
	if len(args) > 0 {
		var hint []report.Remedy
		// A word of --snapshots' (restore, remove, export, import): said in words, since its
		// id is the operator's to choose.
		if slices.Contains([]string{"restore", "remove", "export", "import"}, args[0]) {
			hint = append(hint, report.Hint("--snapshots "+args[0]+" does that, with the snapshot's id"))
		}
		return usage(t, cli.UsageError{Flag: "--snapshot", Word: args[0], Remedies: hint})
	}
	if !t.SnapshotsManual.Enabled {
		report.Error("manual snapshots are off for " + t.Name + ": its config's snapshots: manual is false")
		return 1
	}
	rlog := newReleaseLog("snapshot", t)
	log := report.Default().Tee(rlog.Line)
	log.Info(fmt.Sprintf("taking a snapshot of @%s (%s:%s)", targetRef(t), t.Host, t.Path))
	code := liveSession(t, remote.SnapshotScript(t, projectName, t.SnapshotsManual.Keep), rlog, log, snapshotWords(t))
	rlog.save(t, "snapshot", code, "", takingSnapshot, true)
	return code
}

// snapshotWords are what liveSession says of a take.
func snapshotWords(t *remote.Target) liveWords {
	logs := remote.SeeHint(targetRef(t), "how it ends", "--log")
	return liveWords{
		what:       "snapshot",
		goesOn:     goesOnSays(t, "snapshot", "past its stopped pass", logs),
		cancelling: utterance{msg: "interrupted: the server cancels the snapshot of @" + targetRef(t) + " and starts its services again", details: []string{leavesNow}},
		slow:       utterance{msg: "the server is cancelling it, first waiting for a lock if a release, a sync or another snapshot holds it", details: []string{leavesNow}},
		// Past it once its beat's byte went out, which the server may still not get: then it
		// cancels, and --snapshots tells.
		after:   sessionEnd{"", "the snapshot was past its stopped pass", []report.Remedy{logs, remote.SeeHint(targetRef(t), "whether it was taken", "--snapshots")}},
		before:  sessionEnd{"before the stopped pass ended", "the snapshot may not be taken, and " + staysDown, []report.Remedy{remote.SeeHint(targetRef(t), "whether it was taken", "--snapshots")}},
		hadGone: says("it was past its stopped pass already, and went on", logs),
	}
}
