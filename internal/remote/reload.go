package remote

import (
	"strings"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// ReloadingSays starts the line a reload prints once it holds the lock,
// before the release's id: the operator appends its session's log to
// that release's.
const ReloadingSays = "reloading "

// ReloadScript is --reload on t: the current release with its variables
// as they are now and its imports read again, then its reload: step (else
// ReloadDefault, --release-steps reload run), in one session watched as
// an activation is (WatchEnv). Under the release lock, nothing changes
// until everything is checked: a fetch killed outright recovered, a
// killed sync's holder settled, a marked environment refused (only a sync,
// an import or a restore completes its data), then in the current release
// the imports read again into TargetReloadFile, which the checks read in
// place of the release's (TargetPendingEnv): --missing-vars,
// --check-names, --check-mounts and startChecks (a variable that needs
// another image than the release fetched needs a release, as a reload
// never builds or pulls; and what the server's door would refuse at the
// step's up). A session gone or a signal until then changes nothing
// (waitBeat). From there on it goes on whatever happens to the session,
// its output in the release's server log (followOutput): the new imports
// in place, the owners given (an owner label may be a variable), the step.
// A step that fails leaves the release live, said, nothing restarted: the
// release did not change.
func ReloadScript(t *Target, projectName string) string {
	call := func(args ...string) string { return devopsyCall(projectName, args, false) }
	check := func(args ...string) string { return checkCall(projectName, args) }
	refuse := `{ act_checked $?; rm -f "$rl_pending"; ` + saidOutcome("nothing reloaded") + `; exit "$act_cx"; }`
	noCurrent := sayRemedies(report.Fix("release it first:", "devopsy @"+HintAddress(t)+" --release"))
	// Nothing current: said before the lock, which refuses a missing
	// $base as one removed while it waited.
	return "set -eu\n" + basePrelude(t, activity.KindReload) + `[ -L "$base/current" ] || { devopsy --say error "$base has no current release: nothing to reload" ` + noCurrent + `; exit 1; }
` + strings.TrimPrefix(prelude(t, activity.KindReload, false), "set -eu\n"+basePrelude(t, activity.KindReload)) + "exec 1>&2\n" + NoExit255 + `[ -L "$base/current" ] || { devopsy --say error "$base has no current release: nothing to reload" ` + noCurrent + `; exit 1; }
cur=$(readlink "$base/current"); cur=${cur%/` + CodeDir + `}
rel="$base/$cur"
` + activityHelpers(activity.KindReload, t.Path) + `act_start --release "${cur#releases/}"
rl_pending="$rel/` + TargetReloadFile + `"
rm -f "$rl_pending"
` + watchSession(false) + `# Until the point of no return a signal (the watcher's: the session
# gone) ends it, nothing changed.
trap 'rm -f "$rl_pending"; devopsy --say error "interrupted: nothing reloaded" || true; exit 130' INT TERM HUP
` + releaseImages(projectName, t) + recoverFetch + settleSync(projectName) +
		markRefusal(t, "nothing reloaded", syncFixes(t), activity.ResultRefused, "exit 1") + cutRefusal(t) + `devopsy --say info "` + ReloadingSays + `${cur#releases/}"
cd "$base/current"
` + check("--prepare-release", "reload") + ` || ` + refuse + `
export ` + TargetPendingEnv + `="$rl_pending"
` + check("--missing-vars") + ` || ` + refuse + `
` + check("--check-names") + ` "$base" || ` + refuse + `
` + check("--check-mounts") + ` || ` + refuse + `
` + startChecks(projectName, true, "", refuse) + `if [ -n "${watch_pid:-}" ]; then
` + waitBeat(`{ act_result cancelled; rm -f "$rl_pending"; devopsy --say error "the session ended: nothing reloaded"; exit 1; }`) + `fi
trap '' INT TERM HUP
# From here it goes on whatever happens to the session: the output to
# the release's server log, which the session follows.
` + followOutput(`"$rel"`, ServerLogFile) + `mv -f "$rl_pending" "$rel/` + TargetEnvFile + `"
unset ` + TargetPendingEnv + `
` + call("--mnt-owners") + ` || { act_result failed owners; devopsy --say error "giving the entries of mnt and the named volumes to their owners failed: the reload step does not run" ` + sayRemedies(LogHint(HintAddress(t))) + `; exit 1; }
rs=0
` + call("--release-steps", "reload", "run") + ` || ` + stepFailed("rs") + `
img ran "$base" "$rel" || true
[ "$rs" = 0 ] || act_result failed run
[ "$rs" = 0 ] || devopsy --say error "the reload step failed ($rs): the release stays live, and what it started runs" ` + sayRemedies(LogHint(HintAddress(t))) + ` || true
exit "$rs"
`
}

// startChecks refuse, before anything stops, a script that starts the current release's
// services again (a reload, a sync's holder, a --no-code restore), with refuse, a shell
// command that says so and exits: with run, its run step, a variable that now needs another
// image than the release fetched (--check-images, which only a run step's up meets), and
// whatever starts them, its run step's or devopsy's own (a holder's up), what the server's door
// would refuse at that start (--check-start, nothing without a door). env is variables for the
// checks alone (the pending files standing in for what the start will read), flags
// --check-images' own.
func startChecks(projectName string, run bool, env, refuse string, flags ...string) string {
	s := ""
	if run {
		s += `(cd "$base/current" && ` + env + checkCall(projectName, append([]string{"--check-images"}, flags...)) + `) || ` + refuse + `
`
	}
	return s + `(cd "$base/current" && ` + env + checkStartCall(projectName, false) + `) || ` + refuse + `
`
}

// nothingSaid is a refusal of startChecks that says nothing (what) changed, and exits as the
// check did (checkedExit): the check said its own error (saidOutcome).
func nothingSaid(what string) string {
	return `{ ns_x=$?; ` + saidOutcome(what) + `; exit ` + checkedExit("$ns_x") + `; }`
}

// saidOutcome is shell saying msg, the outcome of what a check refused after the check said
// its own error: info, so one refusal ends on one error (not_live's "said" too).
func saidOutcome(msg string) string {
	return `devopsy --say info "` + msg + `"`
}

// cutRefusal refuses a reload of an activation cut off past its switch
// (ActivatingFile while this script holds the release lock): its run step
// may not have run, and an up alone would start its code without it. In
// --status' words, with what finishes it (Activating.Cut, the one place
// for both: each kind's case made from it, the mark's fields its shell
// variables, read_activating's): an arm for each kind that asks for one, a
// restart's, a sync's holder's, and "*" for any other word the mark holds.
// A sync's partial copy never gets here: markRefusal first.
func cutRefusal(t *Target) string {
	a := HintAddress(t)
	cases := ""
	kinds := append(kindWords(
		// Under "*": its words and its fix are those of a word no kind names.
		forRelease(false),
		// Its own: only a rollback finishes it.
		forRollback(true),
		// Its own: its words name its snapshot, and its fix restores it again.
		forRestore(true)), ActivatingRestart)
	for _, kind := range append(append(kinds, ActivatingSyncKinds...), "*") {
		what, fixes := (&Activating{ID: "$ra_id", Kind: kind, From: "$ra_from", Snapshot: "$ra_snap"}).Cut(a, a, false)
		cases += "    " + kind + `) devopsy --say error "` + what + `: nothing reloaded" ` + sayRemedies(fixes...) + ` ;;
`
	}
	return `if read_activating; then
  act_result refused
  case $ra_kind in
` + cases + `  esac
  exit 1
fi
`
}
