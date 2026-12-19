package remote

import (
	"strconv"

	"github.com/hanoii/devopsy-cli/internal/activity"
)

// activityHelpers is the shell an operation's script writes its activity lines with
// (internals/activity.md), for kind on the environment env (its directory form), defined once
// the script holds the environment's lock: never in basePrelude, or every script would need
// --activity-write. Every call to the writer (activityWrite) has fd 4 closed (the record's lock is
// the script's alone), no stdin, no output and no token: it says nothing, and a gone session's
// full buffers never hold it. The functions:
//
//   - act_start [<writer's options>]: the record opened under its new name and locked on fd 4,
//     then the start, which renames it; act_started set before the writer runs (a start written
//     always has its end looked for). Where the writer writes nothing (ActivityOffExit), or the
//     record cannot be made, the script goes on with no lines.
//   - act_result <result> [<step>]: the end's result, set where the script decides it, before
//     what it says of it (a say that fails, the session gone, still ends it so) and its exit;
//     act_prev the release current again, for rolled-back and rolled-back-down.
//   - act_checked <exit>: act_result for a check that failed with exit (CheckRefusedExit, or
//     CheckStartAgain, refused; LockGaveUpExit busy, a lock's or any wait a check gave up on, the
//     door's for its load included; 130 cancelled; any other failed, the check crashed or could
//     not tell), and act_cx the script's exit for it: the lock's kept, any other 1, a code between
//     devopsy's pieces never reaching the operator.
//   - act_set <field> <id>: a field known only once the operation runs, in the record: the
//     release, once picked (a rollback's, a restore's, a take's), or the snapshot (a take's).
//   - act_leave: no end from the script (an activation left as one cut off past its switch): the
//     next lock-taker's sweep writes its cut.
//   - act_end <status>, on_exit's (NoExit255): the end, at most once (the writer takes the
//     record), by act_result, else by state (actByState).
//   - act_note <kind> [<writer's options>]: a note in this operation.
//   - act_line <result> [<writer's options>]: the operation's one line, an end with no start
//     (an --inherit's, a --vars edit's, oneLineEdit), its exit from on_exit's act_pre_end.
//   - act_left_down <exit>: for a step past the switch that exited exit, true where it went
//     through with services left down (LeftDownExit): their names from LeftDownFile into
//     act_down, which the end carries, and a left-down note at once; false for any other exit.
//
// act_kind is the kind, which a lock wait the script gives up names as what asked, and act_env the
// environment, the note's (act_gave_up).
//
// activityWrite is a script's call of --activity-write, its stderr /dev/null at each site: no
// token, as mutedDevopsyCall's, since it says nothing the session reads (TestScriptsDevopsyCalls).
const activityWrite = "command devopsy " + ActivityWriteFlag

// StopperEnv is the operation a script's devopsy runs in, its record's id
// (activity.RecordID), exported by activityHelpers: a step that stops a service names it on its
// stop line (cmd/devopsy's stopper), unless it runs an operation of its own.
const StopperEnv = "DEVOPSY_INTERNAL_STOPPER"

// AskedEnv is what asked for the script a devopsy runs in (an operation's kind, else devopsy's
// flag), set and exported once where the script's prelude is built (basePrelude, keysPrelude),
// before any wait: the word a lock-gave-up note names, a script's (act_gave_up) or its devopsy's
// (cmd/devopsy's goAsked).
const AskedEnv = "DEVOPSY_INTERNAL_ASKED"

// act_ph is the phase the script is in, which a failure nothing named carries as its step.
func activityHelpers(kind, env string) string {
	return activityHelpersIn(kind, env, `"$base"`)
}

// activityHelpersIn is activityHelpers with the record in dir (a shell word), the environment's
// base for every operation but a destroy, which removes it (DestroyScript): no directory there,
// act_start writes nothing.
func activityHelpersIn(kind, env, dir string) string {
	return `act_rec=` + dir + `/` + activity.RecordPrefix + kind + `.$$ act_kind=` + kind + ` act_env=` + Quote(env) + `
` + StopperEnv + `=` + kind + `.$$; export ` + StopperEnv + `
act_started= act_r= act_step= act_prev= act_ph= act_left= act_down= act_at= act_sf=
act_start() {
  [ -d ` + dir + ` ] || return 0
  # Made first in a subshell, whose failure is quiet, kept from other users (it holds the
  # session's claims, as the log does), then opened by a plain exec: an exec's own redirection
  # of stderr would stay the shell's, and macOS's sh (bash 3.2) loops for good on an exec in a
  # redirected group.
  (umask 077; : >>"$act_rec` + activity.NewSuffix + `") 2>/dev/null || return 0
  exec 4>>"$act_rec` + activity.NewSuffix + `"
  if ! flock -n 4; then
    exec 4>&-
    rm -f "$act_rec` + activity.NewSuffix + `"
    return 0
  fi
  act_started=1
  act_s=0
  ` + activityWrite + ` start ` + kind + ` --record "$act_rec" --pid "$$" --env ` + Quote(env) + ` "$@" 4>&- </dev/null >/dev/null 2>&1 || act_s=$?
  # A writer that failed after its rename (killed) made the record, its start then written or
  # not: kept and locked, it is ended as any, never left unlocked for a sweep while this runs.
  if [ "$act_s" != 0 ] && [ ! -e "$act_rec" ]; then
    act_started=
    rm -f "$act_rec` + activity.NewSuffix + `"
    exec 4>&-
  fi
}
act_result() { act_r=$1; act_step=${2:-}; }
act_checked() {
  act_cx=` + checkedExit("$1") + `
  case $1 in
    ` + refusedCodes + `) act_result refused ;;
    ` + strconv.Itoa(LockGaveUpExit) + `) act_result busy ;;
    130) act_result cancelled ;;
    *) act_result failed ;;
  esac
}
act_set() {
  [ -z "$act_started" ] || ` + activityWrite + ` set "$1" "$2" --record "$act_rec" 4>&- </dev/null >/dev/null 2>&1 || true
}
act_leave() { act_left=1; }
act_note() {
  act_n=$1; shift
  ` + activityWrite + ` note "$act_n" --env ` + Quote(env) + ` --pid "$$" "$@" 4>&- </dev/null >/dev/null 2>&1 || true
}
act_line() {
  act_n=$1; shift
  ` + activityWrite + ` line ` + kind + ` --env ` + Quote(env) + ` --pid "$$" --result "$act_n" "$@" 4>&- </dev/null >/dev/null 2>&1 || true
}
act_left_down() {
  [ "$1" = ` + strconv.Itoa(LeftDownExit) + ` ] || return 1
  act_down=$(cat "$base/` + LeftDownFile + `" 2>/dev/null | tr '\n' ' ')
  rm -f "$base/` + LeftDownFile + `"
  act_note ` + activity.KindLeftDown + ` --down "$act_down"
}
act_end() {
  [ -n "$act_started" ] && [ -z "$act_left" ] || return 0
  # The watcher took the session for gone (its file fired, not by this script's own silence):
  # its cancelled is the end, whatever this exit says (a write to the gone session failing).
  [ -z "${ws_armed:-}" ] || [ ! -e "$ws_armed.fired" ] || [ -n "${ws_own:-}" ] || return 0
  if [ -z "$act_r" ]; then
` + actByState + `  fi
  [ -n "$act_r" ] || return 0
  act_x= act_sx=
  [ "$1" = 0 ] || [ "$act_r" = ok ] || act_x=$1
  case $act_r in
    ` + activity.ResultFailed + `|` + activity.ResultLiveStepFailed + `|` + activity.ResultRolledBack + `|` + activity.ResultRolledBackDown + `|` + activity.ResultNoneLive + `)
      act_step=${act_step:-$act_ph}
      # The step's own exit where the script's is another (a run step's 78 ends it with 1).
      [ -z "${step_rc:-}" ] || [ "$step_rc" = "${act_x:-0}" ] || act_sx=$step_rc ;;
    *) act_step= ;;
  esac
  ` + activityWrite + ` end --record "$act_rec" --result "$act_r" ${act_step:+--step "$act_step"} ${act_x:+--exit "$act_x"} ${act_sx:+` + StepExitFlag + ` "$act_sx"} ${act_prev:+--prev "$act_prev"} ${act_down:+--down "$act_down"} ${act_at:+--at "$act_at"} 4>&- </dev/null >/dev/null 2>&1 || true
}
`
}

// oneLineEdit is the shell of an edit of a variables file written as one line (act_line, the
// helpers of its kind defined before it), which --inherit's and --vars set's and unset's scripts
// share, extra the writer's options of its own (shell words, each after a space): from where it
// is set up, past the script's prelude and its refusals and before its lock, every exit writes
// the line in act_pre_end (NoExit255), by act_result, else by state (actByState: a lock given
// up busy, after its note), but one after ol_written, which the script runs right after its
// file's mv: the line ok, with the names in ol_changed and ol_same, set before it, never a value.
// Whatever ends the script after it (a hint, its session gone) changes nothing of what it wrote.
func oneLineEdit(extra string) string {
	return `ol_on=1 ol_done= ol_changed= ol_same=
ol_line() { act_line "$1" --exit "$2"` + extra + ` ${ol_changed:+--changed "$ol_changed"} ${ol_same:+--same "$ol_same"}; }
act_pre_end() {
  [ -n "$ol_on" ] && [ -z "$ol_done" ] || return 0
  if [ -z "$act_r" ]; then
` + actByState + `  fi
  ol_line "$act_r" "$1"
}
ol_written() { ol_done=1; ol_line ` + activity.ResultOK + ` 0; }
`
}

// actByState is act_end's result where nothing set one: an exit 0 is ok; past an activation's
// complete (act_ph done or after) ok, and in its pruning ok with a prune note (pruning failed
// after the release went live); between its activating mark and its complete (live) none, the
// activation left as one cut off, which --status says too; else 75 busy, 130 cancelled, any
// other failed.
var actByState = `    case $1:$act_ph in
      0:*|*:done|*:after) act_r=ok ;;
      *:prune) act_r=ok; act_note ` + activity.KindPrune + ` --release "${id:-}" --exit "$1" ;;
      *:live) ;;
      ` + strconv.Itoa(LockGaveUpExit) + `:*) act_r=busy ;;
      130:*) act_r=cancelled ;;
      *) act_r=failed ;;
    esac
`

// actChecked is shell ending a script on a check that failed with exit (a shell word): its
// result by the exit (act_checked), then the script's exit.
func actChecked(exit string) string { return `act_checked ` + exit + `; exit "$act_cx"` }

// resultFirst is the line, indented for an if's body, setting result before a shared refusal
// says why (markRefusal, wipingRefusal); none where result is empty, in a script that writes no
// activity.
func resultFirst(result string) string {
	if result == "" {
		return ""
	}
	return "  act_result " + result + "\n"
}
