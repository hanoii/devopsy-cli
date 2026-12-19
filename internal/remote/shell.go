package remote

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/images"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// The shell every script is built from: quoting, devopsy's calls, the locks and their waits,
// and the preludes.

// prelude adds, for release scripts, the checks, the release lock and
// the helpers they share: --destroy may remove $base meanwhile.
//
// Only the upload creates $base: an activation whose release went while
// it waited (--destroy, a failed first release, --releases remove)
// fails instead of making it again.
// closeProject keeps the project's directory in $root its user's alone, failing with a word
// when it cannot: under a root another user enters (a project user's, reaching its tree),
// what its releases and their containers write would be theirs to read.
func closeProject(project string) string {
	dir := `"$root"/` + Quote(project)
	return `chmod 700 ` + dir + ` 2>/dev/null || {
  devopsy --say error "$root/` + project + ` cannot be closed to other users, its owner another: its releases would be theirs to read"
  exit 1
}
`
}

// prelude is basePrelude then releasePrelude: a script of t's release, asked by asked.
func prelude(t *Target, asked string, create bool) string {
	return "set -eu\n" + basePrelude(t, asked) + releasePrelude(t, create)
}

// releasePrelude is prelude past basePrelude.
func releasePrelude(t *Target, create bool) string {
	return `if ` + plainDir + `; then
  devopsy --say error "$base is a plain devopsy directory, not managed with releases: release and rollback do not apply"
  exit 1
fi
if [ -d "$base/current" ] && [ ! -L "$base/current" ]; then
  devopsy --say error "$base/current is a directory, not a link to a release" "containers of a failed release kept restarting and Docker recreated their bind mounts under it, as root" ` + sayRemedies(report.Fix("take them down, remove it, then release again:", "docker compose -p "+t.ComposeName()+" down", `docker run --rm -v \"$base:/env\" alpine rm -rf /env/current`)) + `
  exit 1
fi
` + releaseLock(false, create) + closeProject(strings.SplitN(t.Path, "/", 2)[0]) + `mkdir -p "$base/releases" "$base/shared"
devopsy ` + MntReadyFlag + ` "$base"
# An upload cut off leaves its .tmp, none running while the lock is held,
# and so does an edit of the variables (sharedTemporaries).
# A watcher's file goes with its script: a sync's holder arms its own
# before it waits for this lock.
rm -rf "$base"/releases/*.tmp
for st in ` + strings.Join(sharedTemporaries, " ") + `; do rm -f "$base/shared/$st"; done
for ws_f in "$base"/.devopsy-watch.*; do
  ws_p=${ws_f##*/.devopsy-}
  ws_p=${ws_p#*.}
  [ ! -e "$ws_f" ] || kill -0 "${ws_p%%.*}" 2>/dev/null || rm -f "$ws_f"
done
# make_current releases/<id>: current points at its code.
make_current() { ln -sfn "$1/` + CodeDir + `" "$base/current.new" && mv -Tf "$base/current.new" "$base/current"; }
`
}

// Quote quotes s for a POSIX shell.
func Quote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// inDQ is s spliced into double-quoted shell text as a value: the quotes closed, s through
// Quote, the quotes opened again, so nothing of s expands.
func inDQ(s string) string { return `"` + Quote(s) + `"` }

// QuoteWord is s as one word of a command offered to copy: as it is when no shell reads
// anything in it, else quoted (Quote).
func QuoteWord(s string) string {
	if plainWord.MatchString(s) {
		return s
	}
	return Quote(s)
}

var plainWord = regexp.MustCompile(`^[A-Za-z0-9_./:@%+=,-]+$`)

// runningLine is the line before a step runs.
func runningLine(args []string, phase string) string {
	return sayQuoted(report.InfoLevel, "running 'devopsy "+strings.Join(args, " ")+"' ("+phase+")")
}

func quoteAll(args []string) string {
	q := make([]string, len(args))
	for i, a := range args {
		q[i] = Quote(a)
	}
	return strings.Join(q, " ")
}

// Verbose makes devopsy on the server verbose too (DEVOPSY_VERBOSE).
var Verbose bool

// Color says the operator's terminal takes colors: sessions' lines are
// colored on the operator's machine as they arrive (Terminal),
// and ColorEnv is exported into every session for what the server can
// color itself.
var Color bool

// ColorEnv set means the output ends on a terminal that takes colors,
// even through a pipe: devopsy on a server, whose session has none, so
// its messages and Compose's output (--ansi always) come colored to the
// operator (a sync's push gets it too). Internal: devopsy exports it into
// every session when it colors on the operator's machine; what a person
// sets is FORCE_COLOR (cli.ColorForced).
const ColorEnv = "DEVOPSY_INTERNAL_COLOR"

// Trace, when set, says each SSH command at debug level (-v), and the
// script it runs at trace level (-vv), with the project's secrets masked.
var Trace *report.Logger

// devopsyCall is the remote devopsy invocation, with the project name fixed
// when compose.yaml has none (the release directory would name it), and the
// session's token (proofAssign), by command or exec past the head's devopsy
// function, so no assignment is one a shell may keep. With exec, the shell
// is replaced by devopsy.
func devopsyCall(projectName string, args []string, exec bool) string {
	return devopsyCommand(proofAssign, projectName, args, exec)
}

// stepCall is devopsyCall for a release step, args the project's words: through RunStepFlag, so
// the devopsy that runs them gets the session's token as a project's command does (runStep), and
// its --say says the step's words unproven.
func stepCall(projectName string, args []string) string {
	return devopsyCall(projectName, append([]string{RunStepFlag}, args...), false)
}

// mutedDevopsyCall is devopsyCall for a call whose stderr is /dev/null,
// written after it: no token, since it says nothing the session reads, and
// one it held would be one more process with the token for nothing.
func mutedDevopsyCall(projectName string, args []string) string {
	return devopsyCommand("", projectName, args, false) + " 2>/dev/null"
}

// devopsyCommand is a call of devopsy past the head's function, by command or exec, env the
// call's own assignments before it, marked nested (NestedEnv) as the function's calls are:
// devopsy's own calls write no line of what they exec or read. The one call without the marker
// runs the operator's typed words (typedCall).
func devopsyCommand(env, projectName string, args []string, exec bool) string {
	return devopsyWith(env+nestedAssign, projectName, args, exec)
}

// nestedAssign is the nested marker's assignment for one call (NestedEnv).
const nestedAssign = NestedEnv + "=1 "

// typedCall is the call that runs the operator's typed words on a server (RunScript): exec'd
// with the session's token and no nested marker, so what was typed at a target writes its line.
func typedCall(projectName string, args []string) string {
	return devopsyWith(proofAssign, projectName, args, true)
}

// devopsyWith is a call of devopsy with env's assignments, then DEVOPSY_VERBOSE and the
// project's name where they apply.
func devopsyWith(env, projectName string, args []string, exec bool) string {
	if Verbose {
		env += "DEVOPSY_VERBOSE=1 "
	}
	if projectName != "" {
		env += "COMPOSE_PROJECT_NAME=" + Quote(projectName) + " "
	}
	if exec {
		return env + "exec devopsy " + quoteAll(args)
	}
	return env + "command devopsy " + quoteAll(args)
}

// lockWait takes the lock named lock (activity.Locks) on fd (shared with -s): at once, or saying
// what it waits for, up to 10 minutes, then giving up with LockGaveUpExit.
func lockWait(fd int, lock string, shared bool, what string) string {
	return lockWaitOr(fd, lock, shared, what, lockGaveUpExit)
}

// lockGaveUpExit is lockWait's way out of a wait that ended, by its code (waitEnded).
var lockGaveUpExit = `exit "$wait_rc"`

// lockWaitOr is lockWait running timeout when the wait ends (waitEnded): an
// activation's not_live, so a release that waited in vain is failed, not
// left pending.
func lockWaitOr(fd int, lock string, shared bool, what, timeout string) string {
	opt := ""
	if shared {
		opt = "-s "
	}
	return fmt.Sprintf(`%s || { %sdevopsy --say info "waiting for %s, up to 10 minutes"; lw_s=0; flock %s-w 600 %d || lw_s=$?; [ "$lw_s" = 0 ] || { %s; }; %s}`, lockNow(fd, opt), timerStart("lw_t"), what, opt, fd,
		waitEnded("lw_s", lock, what, `devopsy --say error "`+what+` did not end in 10 minutes"`, timeout), sayTook("lw_t", `"done waiting for `+what+`"`))
}

// waitEnded is what a script's lock wait that did not take its lock runs, flock's status in the
// shell variable st: one a signal ended (above 128) is an interrupt, its code 130, with no note
// and nothing said; one its bound ended writes its note (act_gave_up, lock by its name, held the
// wait's words, in double quotes), then says say, its code LockGaveUpExit. Either sets $wait_rc
// to its code, then runs out, which exits or returns by it: lockWaitOr, keysLock and image_lock
// alike.
func waitEnded(st, lock, held, say, out string) string {
	return `if [ "$` + st + `" -gt 128 ]; then wait_rc=130; else wait_rc=` + strconv.Itoa(LockGaveUpExit) + `; act_gave_up ` + lock + ` "` + held + `"; ` + say + `; fi; ` + out
}

// lockNow takes the lock on fd without waiting, opt its flock options (-s, shared, with
// its space), failing when something holds it: lockWait's first try, image_lock's, and
// a check that never waits (varsApply's in each environment under a level). Each caller
// opens its own fd, image_lock creating its file, a check opening an existing one.
func lockNow(fd int, opt string) string { return fmt.Sprintf("flock -n %s%d", opt, fd) }

// staleHolders removes what an import or a sync's holder killed outright (a reboot) left,
// once the release lock is held: no holder runs then, and their files would read as
// running whenever anything holds the lock (SyncRunning).
const staleHolders = `if [ -e "$base/` + SyncImportingFile + `" ] || [ -e "$base/` + SyncHoldingFile + `" ]; then rm -f "$base/` + SyncImportingFile + `" "$base/` + SyncHoldingFile + `"; fi
`

// heldAlone is what a script runs once it holds the environment's release lock exclusively,
// before anything reads the environment: the activity's sweep (an operation killed outright
// ends as cut), then staleHolders. Every script taking the lock so runs it, through releaseLock
// or on its own (va_apply).
var heldAlone = ActivitySweep + staleHolders

// SweepState is what the sweep reads of $base: what --status reads of a cut (CutLines, the
// release lock the sweep's caller's, and a sync from it never running for the sweep: the sweeper
// may hold its sync lock itself) and the current release, or with none the newest release when
// it failed, in --status' lines. The sweep runs it through sh, $base in its environment
// (cmd/devopsy's sweepState).
var SweepState = CutLines("false", "false") + SyncedID + `if [ -n "$cl_cur" ]; then
  printf 'release\t%s\n' "${cl_cur#releases/}"
else
` + noneStatus + `fi
`

// ActivitySweep is the activity's sweep, run by whoever holds the environment's release lock
// exclusively: --activity-write sweep, which words each operation killed outright as cut where
// --status finds it (SweepState), before staleHolders removes what it reads, skipping the
// script's own record by its name (--self, a holder's, made before its lock; none for a script
// writing no operation), fd 4, its lock, closed for it; then the environment's destroys'
// records beside server.yaml, which the writer finds from $base alone, so it runs for every
// environment, records or not. A level's base (act_level, a project's or an instance's edit)
// names no environment and holds no operation's record: no sweep runs there.
var ActivitySweep = `[ -n "${act_level:-}" ] || ` + activityWrite + ` sweep "$base" --self "${act_rec:-}" 4>&- </dev/null >/dev/null 2>&1 || true
`

// DestroysName is the name of the directory beside server.yaml where the destroys of the
// environment at path (Target.Path) keep their records: <project>.[<instance>.]<environment>.
func DestroysName(path string) string { return strings.ReplaceAll(path, "/", ".") }

// releaseLock takes the environment's release lock on fd 9 (lockWait,
// shared or exclusive), creating $base first with create; without it, a
// $base gone meanwhile fails. A lock taken on a .lock that --destroy
// removed while it waited is no lock (whoever opens
// the path next locks another file), so it opens the path again. A lock
// taken while the shutdown's gate is closed is let go, the gate waited for
// (ShutdownGateFlag), and taken again: nothing begins between a shutdown
// and the start after it. Held exclusively, heldAlone follows; shared,
// staleHolders alone.
func releaseLock(shared, create bool) string {
	mk := `[ -d "$base" ] || { devopsy --say error "$base is gone"; exit 1; }`
	if create {
		mk = `mkdir -p "$base"`
	}
	// The environment named by the session's address, which the operator knows it by, else
	// by its directory (env_on).
	held := heldAlone
	if shared {
		held = staleHolders
	}
	return lockOn(lockFile, `"$base/.lock"`, mk, "the release running on ${env_on:-$base}", shared, true) + held
}

// lockOn takes the lock of file (a shell word) on fd 9, an environment's (activity.LockRelease:
// its release lock, a level's or a plain directory's own), shared or exclusive, held the wait's
// words for what holds it (lockWait), running mk first each time round. open is how file opens:
// lockFile, made when missing, or lockDir, a directory locked itself, which makes nothing in it.
// A lock taken on a file removed while it waited is no lock (whoever opens the path next locks
// another file), so it opens the path again. /dev/fd names the open file on Linux, not on macOS
// (where -ef is always false): checked on the file just opened, compared after the wait only
// where it can, so the loop never spins. gated, a lock taken while the shutdown's gate is closed
// (gateClosed) is let go, the gate waited for (ShutdownGateFlag), and taken again: only a
// release lock is gated.
func lockOn(open, file, mk, held string, shared, gated bool) string {
	then := "  break\n"
	if gated {
		then = `  if ! ` + gateClosed + `; then break; fi
  exec 9>&-
  devopsy ` + ShutdownGateFlag + ` "$(id -un)" || exit $?
`
	}
	return `while :; do
  ` + mk + `
  exec 9` + open + file + `
  if [ /dev/fd/9 -ef ` + file + ` ]; then rl_check=1; else rl_check=; fi
  ` + lockWait(9, activity.LockRelease, shared, held) + `
  if [ -n "$rl_check" ] && ! [ /dev/fd/9 -ef ` + file + ` ]; then continue; fi
` + then + `done
`
}

// lockFile and lockDir are lockOn's ways to open what it locks: a file, made when missing, or a
// directory itself, opened for reading.
const (
	lockFile = ">"
	lockDir  = "<"
)

// removeBase removes $base under its release lock (releaseLock): moved
// aside first, so another session opening $base/.lock while rm -rf runs
// neither locks the going directory nor puts a file in it while rm -rf
// empties it. What rm -rf could not remove goes back to $base, unless a
// new one exists already, so running it again finds it. Its rm -rf holds
// no activity record's lock (fd 4): a destroy killed during it is cut once
// it is gone, its environment gone with nothing left to lock.
const removeBase = `mv "$base" "$base.rm.$$" && { rm -rf "$base.rm.$$" 4>&- || { [ -e "$base" ] || mv "$base.rm.$$" "$base"; false; }; }`

// removeMoved removes what a removeBase cut off during its rm -rf (killed
// outright, a reboot) left moved aside, once its devopsy is gone: its
// data and images went before the move. Each removal is a note in the
// destroy's operation (act_note, DestroyScript's), written before it is
// said: a say that fails (the session gone) loses no note. It runs once
// the destroy's sweep ran, which reads it for where the cut one was.
const removeMoved = `for m in "$base".rm.*; do
  [ -d "$m" ] || continue
  ! kill -0 "${m##*.rm.}" 2>/dev/null || continue
  rm -rf "$m" && act_note ` + activity.KindMovedRemoved + ` && devopsy --say info "removed $m, left by a --destroy cut off while it removed it" || :
done
`

// FeatureCheckEnv set to warn turns the refusal of a server's devopsy
// lacking what a script needs into a warning, the command going on at the
// operator's risk (a local build ahead of the servers): passed to every
// session (Call.Run).
const FeatureCheckEnv = "DEVOPSY_FEATURE_CHECK"

// basePrelude sets $root, $keep and $max_keep from the server's devopsy
// (--release-settings: its user-level config's releases:), $base to the
// target's directory (its path under $root), and $snaps to where its
// snapshots go, with $snap_max_keep (its snapshots:). The
// server decides where releases live, so a laptop and CI always agree.
// It exports the environment's directories for the images' rules only
// for an environment: a server named alone has none, and $base is then
// the root, which every devopsy the script runs would take for one.
//
// It exports AskedEnv as asked, what asked for the script (an operation's kind, else devopsy's
// flag, "" for a script that waits for nothing), before any wait: the one word a lock's wait
// given up names (act_gave_up, and its devopsy's), whatever helpers the script sets after.
func basePrelude(t *Target, asked string) string {
	return basePreludeOf(t, asked, false)
}

// basePreludeOf is basePrelude, for a login shell when shell is set (serverCheck's).
func basePreludeOf(t *Target, asked string, shell bool) string {
	envExport := ""
	if t.Path != "" {
		envExport = `# The images' rules count a snapshot's bookmarks as the environment's own.
export ` + images.SnapshotsEnv + `="$snaps" ` + images.BaseEnv + `="$base"
` + envOn + readMark
	}
	// The detached update check would inherit the scripts' locks (fds 8
	// and 9) and hold them while it asks GitHub. The checks of the
	// server's devopsy say so with a plain echo: it may lack --say.
	return `export DEVOPSY_NO_UPDATE_CHECK=1
` + serverCheck(ServerRef(t), t, shell) + `root=$(setting root)
images_dir=$(setting images)
keep=$(setting keep)
max_keep=$(setting max_keep)
base="$root"/` + Quote(t.Path) + `
act_env=` + Quote(t.Path) + `
` + AskedEnv + `=` + Quote(asked) + `; export ` + AskedEnv + `
# Where this environment's snapshots go: the server's snapshot root, by
# the same path, else its own snapshots/.
snap_root=$(setting snapshot_root)
snap_max_keep=$(setting snapshot_max_keep)
snaps="$base/snapshots"
[ -z "$snap_root" ] || snaps="$snap_root"/` + Quote(t.Path) + `
` + envExport
}

// envOn sets $env_on, the environment as what a script says names it: the session's address
// (as typed, which the operator knows it by), else its directory.
const envOn = `env_on=$base; [ -z "${` + AddressEnv + `:-}" ] || env_on="@$` + AddressEnv + `"
`

// serverPrelude is basePrelude for a script of the server's (--gc, --server-info,
// --project-users, --server-setup), which acts on no environment: t's path left out, even
// for an environment's address, so that it exports none, which every devopsy it runs would
// take for the one it acts on.
func serverPrelude(t *Target, asked string) string {
	s := *t
	s.Path = ""
	return basePrelude(&s, asked)
}

// LockGaveUpExit is devopsy's exit when a wait for a lock or another process gave up, nothing
// changed: run it again (lockWait in a script, boundedWait in Go). Documented, as 75 is
// sysexits' EX_TEMPFAIL.
const LockGaveUpExit = 75

// LeftDownExit is a --snapshot-step's exit (release-record done, restored) when it went through
// but services the operation stopped did not start again, named in LeftDownFile: its script
// goes on, then ends live-services-down, exiting 1. Between devopsy's pieces only.
const LeftDownExit = 7

// LiveServicesDownExit is a new release's script's exit when it went through but left services
// down (live-services-down, said), or its start of them failed (startedStep): its operator runs the release's local after steps, then
// exits 1. Between devopsy's pieces only; a restore, with no local after steps, exits 1.
const LiveServicesDownExit = 78

// SnapshotSkippedExit is --snapshot-step release-check's exit when the release takes no
// snapshot (said), which its script goes on from: between devopsy's pieces only.
const SnapshotSkippedExit = 3

// SnapshotReceiveCutExit is --snapshot-step receive's exit when its stream ended before its
// end-of-archive blocks (said), its session's end with nothing stored, which a snapshot's import
// ends cancelled: between devopsy's pieces only, its script exiting 1.
const SnapshotReceiveCutExit = 3

// CheckImagesReleaseExit is --check-images' exit when something needs another image than
// the release fetched (a release applies it), and CheckImagesMissingExit --hint's when compose
// requires a variable that is not set (neither a reload nor a release goes until it is): read
// by --vars' check (Applied.Word), between devopsy's pieces only.
const (
	CheckImagesReleaseExit = 3
	CheckImagesMissingExit = 4
)

// ImagesRebuildExit is --images restore's exit when an image the release builds is gone, which
// its script fetches and restores again: between devopsy's pieces only, every failure of
// devopsy's exiting 1.
const ImagesRebuildExit = 4

// CheckRefusedExit is the exit of a check a release's, reload's or restore's script runs
// (--prepare-release, --missing-vars, --check-names, --check-mounts, --check-images,
// --check-start, --images check and restore, the snapshot steps' checks) when it refused, having
// said why (a report.Refusal, or the door's refusal of its load, by its kind), which the script's
// activity writes as refused, any other failure
// of the check as failed (act_checked): between devopsy's pieces only, the script exiting 1 as
// for any failure. A check exits it only on a call that asks (CheckCodesEnv).
const CheckRefusedExit = 5

// CheckCodesEnv set on a check's call (checkCall) asks for its refusal's codes, CheckRefusedExit
// and CheckStartAgain, which the script reads (act_checked, a restart's gate); a call
// without it gets 1 for any failure: a code between devopsy's pieces never reaches whoever ran a
// check that does not read it (a snapshot's take, a check run in place). LockGaveUpExit, a
// documented code, is no refusal's and needs no asking (any check's for a wait it gave up on, the
// door's for its load included).
const CheckCodesEnv = "DEVOPSY_INTERNAL_CHECK_CODES"

// CheckedExit is a check's failed exit, code, as the exit of what ran the check (an import's
// judge): LockGaveUpExit kept, a wait that ran out with nothing changed (docs/local.md), any other
// 1, so no other code between devopsy's pieces leaves it. checkedExit is the same rule in shell.
func CheckedExit(code int) int {
	if code == LockGaveUpExit {
		return code
	}
	return 1
}

// checkedExit is CheckedExit in shell, code a shell word holding a check's failed exit
// (act_checked, and so fr_checked, a sync holder's start checks, nothingSaid).
func checkedExit(code string) string {
	gaveUp := strconv.Itoa(LockGaveUpExit)
	return `$((` + code + ` == ` + gaveUp + ` ? ` + gaveUp + ` : 1))`
}

// refusedCodes is the case pattern of a check's refusal codes, as a script reads them
// (act_checked).
var refusedCodes = strconv.Itoa(CheckRefusedExit) + "|" + strconv.Itoa(CheckStartAgain)

// checkCall is devopsyCall for a check whose refusal's code the script reads (CheckCodesEnv).
func checkCall(projectName string, args []string) string {
	return devopsyCommand(proofAssign+CheckCodesEnv+"=1 ", projectName, args, false)
}

// ShellOpensEnv set on --release-settings' call says the script opens a login shell
// (--shell-host): a door whose settings do not read is then a warning, the shell opening on an
// environment whose names it cannot tell are a project user's, since that shell is where its
// admin fixes them. Between devopsy's pieces only.
const ShellOpensEnv = "DEVOPSY_INTERNAL_SHELL_OPENS"

// SettingsRefusedExit is --release-settings' exit when it refused the environment it was
// given, having said why: the script then stops without a line of its own.
const SettingsRefusedExit = 3

// serverCheck refuses a server's devopsy lacking a feature the script
// needs ($devopsy_needs, Call.Run's needsLine), before anything else, naming @ref in
// the upgrade hint: one too old to list its features (features=) lacks
// them all. It leaves its --release-settings in $settings, which given
// t's project and compose name refuses one that is not the server user's
// to act on, only for a script on an environment (t.Path): a server's
// script acts on none, even by an environment's address, and defines setting, which prints
// one of them by its key. For a login shell (shell), it asks with ShellOpensEnv. Its lines are
// a plain echo: the server's devopsy may lack --say.
func serverCheck(ref string, t *Target, shell bool) string {
	upgrade := report.Fix("upgrade it:", "devopsy @"+ref+" --upgrade")
	risk := report.Fix("set " + FeatureCheckEnv + "=warn to go on at your own risk")
	env := ""
	if name := t.ComposeName(); t.Path != "" && name != "" {
		env = " " + Quote(t.Project.Name) + " " + Quote(name)
	}
	assign := proofAssign
	if shell {
		assign += ShellOpensEnv + "=1 "
	}
	call := assign + "command devopsy --release-settings"
	return `settings=$(` + call + env + `) || { [ $? = ` + strconv.Itoa(SettingsRefusedExit) + ` ] || ` + echoLine(report.ErrorLevel, "the server's devopsy cannot tell its release settings", upgrade) + `; exit 1; }
# setting prints one of them, by its key.
setting() { printf '%s\n' "$settings" | sed -n "s/^$1=//p"; }
# What this script calls that the server's devopsy lacks (Needs).
server_features=" $(printf '%s\n' "$settings" | ` + featuresOf + `) "
missing=
for f in ${` + needsEnv + `:-}; do
  case "$server_features" in *" $f "*) ;; *) missing="$missing${missing:+, }$f" ;; esac
done
if [ -n "$missing" ]; then
  if [ "${` + FeatureCheckEnv + `:-}" = warn ]; then
    ` + echoLine(report.WarnLevel, "the server's devopsy lacks what this needs ($missing): going on anyway ("+FeatureCheckEnv+"=warn), and it may fail halfway", upgrade) + `
  else
    ` + echoLine(report.ErrorLevel, "the server's devopsy lacks what this needs ($missing)", upgrade, risk) + `
    exit 1
  fi
fi
`
}
