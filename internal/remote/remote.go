// Package remote runs devopsy on a server over SSH: `devopsy @<target> ...`.
//
// A target, in .devopsy/config.yaml, names an SSH destination and an
// environment of the project; its path on the server holds:
//
//	releases/<id>/   one copy of the project per release
//	current          symlink to the live release
//	shared/          kept across releases and linked into each release's
//	                 .devopsy/: .env, mnt/ and anything else put there
//
// Commands always run through `current`, so the paths compose stores in
// containers (bind mounts) stay valid when old releases are pruned.
//
// Rules: the Areas index in AGENTS.md.
package remote

import (
	"cmp"
	"path/filepath"
	"slices"
	"strings"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/images"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// TargetWhereLines are the lines devopsy writes itself into a release's TargetEnvFile about
// where it runs, which a restore takes from the current release, never the snapshot's (an
// imported snapshot names another server), and TargetCommitLine the commit released, which a
// restore keeps from its snapshot. Together they are devopsy's own lines there
// (TargetOwnLine): every other line above the imports is the config's.
var TargetWhereLines = []string{"COMPOSE_PROJECT_NAME", "DEVOPSY_PROJECT", "DEVOPSY_INSTANCE", "DEVOPSY_ENVIRONMENT", "DEVOPSY_TARGET", "DEVOPSY_PARENT", "DEVOPSY_PARENT_TARGET"}

// TargetCommitLine is the commit a release was made from, in its TargetEnvFile.
const TargetCommitLine = "DEVOPSY_RELEASE_COMMIT"

// TargetOwnLine says whether name is one of the lines devopsy writes itself into a release's
// TargetEnvFile, by its name: a config env that sets one is taken for devopsy's.
func TargetOwnLine(name string) bool {
	return name == TargetCommitLine || slices.Contains(TargetWhereLines, name)
}

// A release's directory, releases/<id>, holds the project as uploaded in
// CodeDir, where current points and the commands run, and devopsy's own
// files beside it, never in the project's tree: a build context sees only
// the project.
const (
	// CodeDir is the project's tree in a release's directory.
	CodeDir = "code"
	// TargetEnvFile is the release's environment, from the target's env.
	TargetEnvFile = "devopsy-target.env"
	// TargetReloadFile, beside it, is what a reload's imports resolve to
	// (its own lines, then the imports read again) until its checks pass
	// and it takes TargetEnvFile's place: TargetPendingEnv names it
	// meanwhile.
	TargetReloadFile = TargetEnvFile + ".reload"
	// RecordFile describes the release: id, commit, branch, who, mode.
	// The server's images read its mode (images.ModeOf).
	RecordFile = images.RecordFile
	// LogFile is the session's log of its release, then of each rollback
	// to it and sync into it: what the operator's devopsy said and saw,
	// the server's lines up to the switch, each after its time, saved by
	// the operator (releaseLog). ServerLogFile has the rest; --log joins
	// them.
	LogFile = "devopsy-log-session"
	// ImagesFile lists the images it runs, for its own tags (releaseImages).
	ImagesFile = images.ListFile
	// FailedFile marks a release that never went live or whose run failed.
	FailedFile = "devopsy-failed"
	// FailedSpareFile is an empty file an upload makes, or an activation at its fetch's start, which marking
	// the release failed renames to FailedFile (markFailed): a rename needs no new inode, so a
	// disk that filled meanwhile still takes the mark.
	FailedSpareFile = "devopsy-failed.spare"
	// FetchingFile marks a new release while it fetches its images: one
	// left behind was interrupted without a signal (a CI session that
	// dropped), and img recover finishes what its script would have.
	FetchingFile = images.FetchingFile
	// RolledBackFile marks the release a rollback left.
	RolledBackFile = images.RolledBackFile
	// PendingFile marks a release from its upload until its switch.
	PendingFile = images.PendingFile
	// ServerLogFile is what the server printed from the switch on, as it
	// printed it, a LogSection line before each activation's part
	// (followOutput): written whatever happens to the session.
	ServerLogFile = "devopsy-log-server"
	// SnapshotLogFile is what a snapshot's tars printed under the
	// snapshot lock alone, a LogSection line before each part, beside the
	// release its snapshot went with: a release snapshot's detached tar
	// (releaseTarDetached), which no session follows, and a manual take's
	// past its stopped pass (SnapshotScript, followOutput), which its own
	// session follows. Each log is written and followed only under its
	// own lock: a session that follows ServerLogFile under the release
	// lock (a reload, a sync's run step) never relays a tar's lines it
	// cannot prove, and a tar's lines never land inside its part.
	SnapshotLogFile = "devopsy-log-snapshot"
	// ProofsFile holds the token of each part of ServerLogFile and
	// SnapshotLogFile, one a line, written before the part (proofsKept):
	// --log proves those logs' lines by them alone, never by one a log
	// names.
	ProofsFile = "devopsy-log-proofs"
)

// logMade is shell making the log at path (a shell word: a release's ServerLogFile or
// SnapshotLogFile, the deploy user's alone, umask 077), or keeping it as it is, failing when it
// cannot: made where its writer must not fail later (past a switch, a stopped pass).
func logMade(path string) string {
	return `(umask 077; : >>` + path + `)`
}

// logMadeOr is shell making the log file of the release in dir (a shell word, logMade) before
// anything stops, else running what fail gives for the log's creation (its words, for example
// "the server log's creation"), which ends the script failed in step log.
func logMadeOr(dir, file string, fail func(creation string) string) string {
	return `if ! ` + logMade(dir+`/`+file) + `; then
  ` + fail(releaseLog(file).creation()) + `
fi
`
}

// refusedSaying is a take's or a --no-code restore's way out of logMadeOr: its error says outcome
// (the operation's, for example "no snapshot taken") and that nothing stopped.
func refusedSaying(outcome string) func(string) string {
	return func(creation string) string {
		return `act_result failed log; devopsy --say error "` + creation + ` failed: ` + outcome + `, nothing stopped"; exit 1`
	}
}

// notLiveLog is an activation's way out of logMadeOr, before its switch: not live, in step log.
func notLiveLog(creation string) string { return `not_live 1 "` + creation + `" log` }

// proofsKept is a script's line appending the session's token to the
// ProofsFile in dir (a shell word, a release's directory), the session
// user's alone, before a part of that release's server or snapshot log: nothing
// with no token, and a write that fails loses only --log's proof.
func proofsKept(dir string) string {
	return `[ -z "${` + ProofVar + `:-}" ] || (umask 077; printf '%s\n' "$` + ProofVar + `" >>` + dir + `/` + ProofsFile + `) 2>/dev/null || true
`
}

// ActivatingFile marks an environment ($base) from an activation's switch
// to its end, whichever way it ends: the release's id, the activation's
// kind (release, rollback, restore; restart once a failed run step goes
// back, its id the release restarted, the failed one next), the release
// it replaced and a restore's snapshot, tab separated. A sync's holder
// writes one too, from its finish's accepting the copy to its run step's
// end (ActivatingSyncKinds: its kind, sync or reset, its third field the
// parent), unless one names current already. One there while nothing holds the
// release lock is an activation cut off past its switch (killed outright,
// a reboot), or a sync past its copy, which nothing interrupts otherwise: its run step may not
// have run (one naming a release that is not current was cut before its
// switch). --status and --releases say so (CUT); a --rollback finishes
// a cut rollback, never going one release further back, and any other
// activation marks the release it left rolled back; the next activation
// replaces it, and the current release's run step run again (a sync's,
// a --no-code restore's) removes a cut release's, full restore's,
// restart's or sync's (clearCut). Decided 2026-10-27 over finishing it by itself: a
// run step started by whatever takes the lock next would surprise more
// than help.
const ActivatingFile = ".devopsy-activating"

// LeftDownFile, in an environment's directory, names the services a step past the switch could
// not start again (LeftDownExit), one a line, for its script to read and remove.
const LeftDownFile = ".devopsy-left-down"

// ActivatingRestart is the kind an ActivatingFile holds once a failed run step went back: no
// activation's kind, the way back of any of them, its id the release restarted and its from
// the failed one.
const ActivatingRestart = "restart"

// ActivatingSyncKinds are the kinds a sync's holder writes into an ActivatingFile while its run
// step runs, its own (activity.KindSync, activity.KindReset): no activation's, as
// ActivatingRestart is none, its third field the parent the data is from.
var ActivatingSyncKinds = []string{activity.KindSync, activity.KindReset}

// BySync says the mark is a sync's holder's (ActivatingSyncKinds).
func (a *Activating) BySync() bool { return slices.Contains(ActivatingSyncKinds, a.Kind) }

// Activation says the mark is an activation's past its switch, of a kind an activation writes
// (never a restart's, a sync's or a word no kind names).
func (a *Activating) Activation() bool {
	_, ok := byKindWord(a.Kind, forRelease(true), forRollback(true), forRestore(true))
	return ok
}

// dockerGone is the shell that, when Docker does not answer (the machine shutting down, whose
// stop ended a step, or the daemon gone), says words as an error with the way to see how to
// finish once it answers, leaves the operation's record unended (act_leave) and exits $v: a
// restart, a start or a report could only fail too, and the mark kept is what --status names
// and the next release finishes. timeout: a daemon stopping can hang a call, under the lock.
func dockerGone(t *Target, v, words string) string {
	return `if ! { if command -v timeout >/dev/null 2>&1; then timeout 5 docker version; else docker version; fi; } >/dev/null 2>&1; then
  devopsy --say error "` + words + `" ` + sayRemedies(report.Hint("once Docker answers again, to see how to finish it:", "devopsy @"+HintAddress(t)+" --status")) + `
  act_leave
  exit "$` + v + `"
fi
`
}

// ranStep is the shell right after a run step again of a release cut off past its switch (a
// sync's holder, a --no-code restore), its code in $v, before anything it starts after it: gone
// through, its mark goes (clearCut, id the release's); failed while Docker does not answer, it
// is left as cut (dockerGone, words); failed otherwise, own, the shell that removes the
// script's own mark, runs ("" for none).
func ranStep(t *Target, v, id, words, own string) string {
	s := `if [ "$` + v + `" = 0 ]; then
` + indent(clearCut(id), "  ") + `else
` + indent(dockerGone(t, v, words), "  ")
	if own != "" {
		s += indent(own, "  ")
	}
	return s + "fi\n"
}

// clearCut is the shell that removes ActivatingFile when it names the
// release id (a shell word) as cut, for a script that just ran that
// release's run step again (a sync's holder, a --no-code restore): the
// run step it may have skipped has run. The data's restore
// mark (SyncIncompleteFile) is another file, never touched here.
func clearCut(id string) string {
	cleared := kindWords(
		// The run step it may have skipped is its release's, which just ran.
		forRelease(true),
		// Never: a cut rollback stays, finished only by a --rollback, which also marks
		// the release it left.
		forRollback(false),
		// As a release: its release's own run step is the one it may have skipped.
		forRestore(true))
	// A restart's too: the release restarted is current, and its run step just ran. A sync's
	// holder's (its own, once its run step went through, or an earlier one's cut in it): the
	// run step it may have skipped is the current release's.
	cleared = append(append(cleared, ActivatingRestart), ActivatingSyncKinds...)
	return `if read_activating && [ "$ra_id" = ` + id + ` ]; then
  case $ra_kind in ` + strings.Join(cleared, "|") + `) rm -f "$base/` + ActivatingFile + `" ;; esac
fi
`
}

// Activating is an ActivatingFile's line: the release's id, the
// activation's kind, the release it replaced (the failed one for a
// restart) and a restore's snapshot.
type Activating struct{ ID, Kind, From, Snapshot string }

// ParseActivating reads an ActivatingFile's line; nil without an id and
// a kind.
func ParseActivating(line string) *Activating {
	f := strings.Split(strings.TrimRight(line, "\n"), "\t")
	if len(f) < 2 || f[0] == "" || f[1] == "" {
		return nil
	}
	f = append(f, "", "")
	return &Activating{ID: f[0], Kind: f[1], From: f[2], Snapshot: f[3]}
}

// Cut is what --status says of a cut activation, and what finishes it:
// the release again (ref the release's address
// as typed, an alias's with its source), a rollback again, a restore
// again (ref the target's as typed); a sync where a sync's partial copy
// (syncPartial) refuses a release, and its run step finishes the cut one.
// A sync's holder cut in its run step (BySync) offers the release again unless a partial copy
// refuses it, then a sync again.
func (a *Activating) Cut(ref, releaseRef string, syncPartial bool) (what string, fixes []report.Remedy) {
	release := report.Fix("release it again:", "devopsy @"+releaseRef+" --release")
	if a.BySync() {
		// In the activity's words for a holder cut past its copy (activity.AtCopied). A release
		// first, which runs the run step on the data as it is (an import or a restore since may
		// have replaced the copy), unless a partial copy refuses it; else a sync again.
		if !syncPartial {
			fixes = append(fixes, report.Fix("to run the run step on the data as it is now, release it again:", "devopsy @"+releaseRef+" --release"))
		}
		fixes = append(fixes, report.Fix("to replace the data with the parent's, sync it again:", "devopsy @"+ref+" --sync"))
		return activity.CutWords(activity.Line{Kind: a.Kind, Parent: a.From, Release: a.ID, At: activity.AtCopied}), fixes
	}
	// In the activity's words for the cut it ends (activity.CutWords).
	l := activity.Line{Kind: a.Kind, Release: a.ID, Snapshot: a.Snapshot, At: activity.AtSwitch}
	// A release again, or the sync whose run step is the release's: a release's fix, a
	// restart's (a release whose run step failed went back to it), and that of a kind this
	// devopsy does not know, which a mark read from a server may hold.
	again := release
	if syncPartial {
		again = report.Fix("finish it with a sync:", "devopsy @"+ref+" --sync")
	}
	fix := again
	if own, ok := byKindWord(a.Kind,
		forRelease(again),
		// Only a rollback finishes it: it marks the release it left.
		forRollback(report.Fix("finish it:", "devopsy @"+ref+" --rollback")),
		// The restore again, from its snapshot.
		forRestore(report.Fix("run it again:", "devopsy @"+ref+" --snapshots restore "+a.Snapshot))); ok {
		fix = own
	}
	if a.Kind == ActivatingRestart {
		// A failed run step's way back: current restarted.
		l = activity.Line{Release: a.From, Prev: a.ID, At: activity.AtRestart}
	}
	return activity.CutWords(l), []report.Remedy{fix}
}

// ReleaseFile is name, one of a release's devopsy files, for the project
// at projectDir (its .devopsy/, through current or not): beside the
// release's code/. "" when projectDir is not under a code/ directory; the
// file may still not exist (a local project in a folder named code).
func ReleaseFile(projectDir, name string) string {
	real, err := filepath.EvalSymlinks(projectDir)
	if err != nil {
		return ""
	}
	code := filepath.Dir(real)
	if filepath.Base(code) != CodeDir {
		return ""
	}
	return filepath.Join(filepath.Dir(code), name)
}

// UpgradeHint is the command that upgrades t's server's devopsy.
func UpgradeHint(t *Target) string { return "devopsy @" + ServerRef(t) + " --upgrade" }

// ServerRef names t's server in hints, a server's command's included (--upgrade): the alias
// as typed, else the server alone (<host>:).
func ServerRef(t *Target) string {
	if t.Alias != "" {
		return t.Alias
	}
	return t.Host + ":"
}

// HintAddress is the address a hint to release, roll back, sync or
// restore names, in a script or on the operator's machine: the alias as
// typed when it has source: (it releases only from its checkout), the
// resolved one for an alias without (it cannot release at all), else the
// address as typed (TypedAddress), which works in the checkout it was
// typed in.
func HintAddress(t *Target) string {
	switch {
	case t.Alias != "" && t.Source != "":
		return t.Alias
	case t.Alias != "":
		return cmp.Or(t.Address, t.Name, t.Host)
	}
	return cmp.Or(t.Typed, t.Address, t.Name, t.Host)
}

// PrepareScript runs devopsy --prepare-release (cli.PrepareRelease) in a
// new release before it becomes current, with not_live defined; %s is the
// call. It checks the project's devopsy.role is free on the host and writes
// its devopsy.import labels into the release's target.env, so rollbacks
// keep what each release had. Only for projects with those labels (outside
// comments). The role it takes, which nothing running held, is pr_role,
// noted once the release is current (goLive).
const PrepareScript = `pr_role=
if grep -qsE '^[^#]*devopsy\.(role|import\.)' "$code"/.devopsy/compose.yaml "$code"/.devopsy/compose.override.y*ml; then
  pr_role=$(cd "$code" && %s) || not_live $? ` + NotLiveChecked + `
fi
`

// enter changes to where commands run: the current release, or the path
// itself for a plain devopsy directory (a project maintained in place), for a login shell
// when shell is set (basePreludeOf).
func enter(t *Target, shell bool) string {
	return basePreludeOf(t, "", shell) + `if [ -d "$base/current" ]; then
  cd "$base/current"
elif [ -d "$base/.devopsy" ]; then
  cd "$base"
else
  devopsy --say error "$base has no release and no .devopsy/ project" ` + releaseFirst(t, "") + `
  exit 1
fi
`
}

// RunScript runs args in the current release, or in a plain directory: the operator's typed
// words, through the one call with no nested marker (typedCall), so they write their line.
func RunScript(t *Target, projectName string, args []string) string {
	// The operator's own arguments, through "$@": never read as the
	// script's needs (Needs), since a server's devopsy that lacks one
	// says so itself.
	return "set -eu\n" + enter(t, false) + "set -- " + quoteAll(args) + "\n" + typedCall(projectName, nil) + `"$@"` + "\n"
}

// ShellScript opens the user's login shell where commands run: the current
// release, or the path itself for a plain directory.
// Its line in the activity log, last before the exec (shellHostLine).
func ShellScript(t *Target) string {
	return "set -eu\n" + enter(t, true) + shellHostLine(t.Path) + `exec "${SHELL:-/bin/sh}" -l` + "\n"
}

// RootShellScript opens the user's login shell in the server's release
// root: --shell-host on a server named alone, its line a server's (no env).
func RootShellScript(t *Target) string {
	return "set -eu\n" + basePrelude(t, "") + `cd "$root"
` + shellHostLine("") + `exec "${SHELL:-/bin/sh}" -l
`
}

// shellHostLine is a --shell-host's line in the activity log, on the environment env (its
// directory form, "" for the server's own): optional (act_try), so a shell is never refused for
// the log, and nothing on a server whose writer lacks the kind. --shell-host --root writes none.
func shellHostLine(env string) string {
	s := "act_try " + ActivityExecFeature + " line " + activity.KindShellHost + " --pid $$"
	if env != "" {
		s += " --env " + Quote(env)
	}
	return s + "\n"
}

// RootUserShellScript opens root's login shell in its home: --shell-host
// --root. Nothing of the deploy user's applies to root (its settings, its
// release root, devopsy in its PATH), so it reads none of them.
func RootUserShellScript() string {
	return `exec "${SHELL:-/bin/sh}" -l` + "\n"
}

// UpgradeScript replaces the server's devopsy, as the deploy user, who owns
// it (devopsy-server installs it so): devopsy --upgrade [version].
func UpgradeScript(args []string) string {
	return "set -eu\n" + devopsyCall("", append([]string{"--upgrade"}, args...), true) + "\n"
}

// VersionScript prints the server's devopsy --version, its first line naming the version:
// --match-server-version. Every release has it, so any server's devopsy answers.
func VersionScript() string {
	return "set -eu\n" + devopsyCall("", []string{"--version"}, true) + "\n"
}
