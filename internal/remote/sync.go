package remote

import (
	"cmp"
	"fmt"
	"os"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/images"

	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/vocab"
)

// A sync copies a parent environment's data (shared/mnt) into a child's,
// host to host: devopsy @<child> --sync, and a child's first release.
// devopsy opens two sessions: the holder, on the child's server, which takes
// the child's release lock, stops what its devopsy.data.stop labels say
// (cli.DataStops) and prints SyncMarker; then the push, on the
// parent's server, which copies (devopsy --sync-push): rsync, then each
// stream through a spool file in the child's directory (StreamSpool). The
// push's result goes back to the holder on its stdin, go or abort, and the
// holder restarts the services and runs the release's run step.

// HalfCopiedNotice follows "mnt/<entry>" when a copy was cut: what a
// service that reads the entry raw is left with.
const HalfCopiedNotice = "is half copied: what runs on it waits for a sync that completes it"

// What a sync writes into the child's directory ($base), so the child
// knows what happened to its data whatever its answer says: the push's
// first write into the child (rsync or an import) claims the gate,
// SyncStartedFile, which then records the writers: each import appends
// a WriterLine before it writes, and the last write appends a DoneLine.
// The holder decides by taking that record in one move (SyncTakenFile):
// a writer appending after it finds no file and stops. Its own sync's
// done is go (the copy is complete), taken without it partial (written
// in part: what the sync stopped stays down, SyncIncompleteFile, and
// whatever still writes is ended, --sync-services finish partial),
// nothing taken the answer (nothing written). A holder that never
// decided (killed) leaves them for whoever takes the lock next
// (--sync-services settle), which ends the writers first.
const (
	// SyncOpenPrefix and the sync's id name the gate (SyncOpenFile).
	SyncOpenPrefix  = ".devopsy-sync.open."
	SyncStartedFile = ".devopsy-sync.started"
	// SyncTakenFile is SyncStartedFile once the holder decided, until its
	// finish ended what the record names.
	SyncTakenFile = ".devopsy-sync.taken"
	// SyncHoldingFile says a sync's holder holds the child's lock, from
	// before its prepare to after its finish: with the lock held
	// (SyncRunning), a sync runs. One a killed holder left counts for
	// nothing once the lock is free.
	SyncHoldingFile = ".devopsy-sync.holding"
	// SyncLockFile is an environment's sync lock: a push from it or an
	// export of it holds it exclusively (syncSourceLock).
	SyncLockFile = ".devopsy-sync.lock"
	// SyncClonePrefix, then the sync's id (an export's: export.<pid>),
	// names a push's or an export's reflink clone of what it copies, on
	// the parent: the services stop for the clone, the copy is made from
	// it. Root's files, removed as root once copied; one a devopsy killed
	// outright left goes with the next holder of the sync lock.
	SyncClonePrefix = ".devopsy-sync.clone."
	// SyncIncompleteFile marks an environment whose data no sync
	// completed on, or whose import did not complete (IncompleteImport):
	// one line, IncompleteLine. Releases and rollbacks refuse, a push
	// from it too, until a sync (or for an import, a complete import of
	// its service or --resolved) removes it.
	SyncIncompleteFile = ".devopsy-sync.incomplete"
	// SyncWipingFile marks a reset's wipe from its start to its end (wipeData): left, the
	// reset was cut while it took the containers down and emptied mnt, before it gave the
	// owners back, which only a reset completes. It names that reset's sync id, for the
	// activity's sweep.
	SyncWipingFile = ".devopsy-sync.wiping"
	// SyncImportingFile says an --import holds the environment's release
	// lock (ImportScript writes it once it holds it, and removes it on
	// its way out): with the lock held (ImportRunning), an import runs.
	SyncImportingFile = ".devopsy-sync.importing"
	// SyncedFile is the child's record of its last sync that completed
	// (finish child go accepted it): its UTC time, the parent's address
	// and whether the parent was on the child's server ("same", else
	// "other", as the sync found it), and the sync's id (SyncIDEnv, which
	// the activity's sweep tells a holder cut past its copy by: SyncedID),
	// tab separated, written by the
	// child's devopsy itself, so
	// --status's "last synced" holds whatever happened to the operator's
	// session (its log, which said it before, is saved only by a session
	// that lasted).
	SyncedFile = ".devopsy-sync.synced"
)

// EnvLabel and TaskLabel label every container devopsy starts itself
// (ContainerLabels): whose it is, the compose name of the environment
// whose data it works on, and what it does, a task (TaskOwners and the
// rest, SyncTask). Every cleanup finds devopsy's containers by them (a
// docker ps filter on both, or EnvLabel alone for all of an
// environment's), never by name: each guarantee is a filter value, so a
// holder's (SyncTask of its id) can never match another sync's or the
// parent's clone. Not devopsy.data*: those are the project's labels.
const (
	EnvLabel  = "devopsy.env"
	TaskLabel = "devopsy.task"
)

// The tasks of devopsy's containers (TaskLabel), each its own filter:
// a release's or a local command's owners' step; an import's or a
// restore's extraction and its owners'; the source side of a push's or
// an export's copy (the reflink check, the clone, its removal, the
// rsync daemon); a snapshot's; an export's tar; --destroy's. What
// writes a sync's copy into the child is SyncTask's.
const (
	TaskOwners   = "owners"
	TaskImport   = "import"
	TaskSource   = "source"
	TaskSnapshot = "snapshot"
	TaskExport   = "export"
	TaskDestroy  = "destroy"
)

// SyncTask is the task of what writes sync id's copy into the child:
// its rsync, clone and owners' containers, the receive's, a reset's wipe.
// The child's holder removes those of its own id once it decides.
func SyncTask(id string) string { return "sync-" + id }

// ContainerLabels are docker run's options labelling a container of
// devopsy's for env (a compose name) and task.
func ContainerLabels(env, task string) []string {
	return []string{"--label", EnvLabel + "=" + env, "--label", TaskLabel + "=" + task}
}

// ImportMarker is the line devopsy --import on a server prints on stderr
// right before its first write, and waits for a byte from the session
// after it: the operator's devopsy sends one on it unless interrupted, so
// a session gone between the data and the write imports nothing. From the
// byte on, the import finishes on its own, whatever happens to the
// session.
const ImportMarker = "devopsy-internal-import"

// SyncOpenFile is sync id's gate: the holder writes it (the parent's
// address and the id) before its marker and removes it before deciding;
// the first write renames it to SyncStartedFile, and one that finds
// neither never starts. Named by the id, so the rename alone decides: a
// write can only ever claim its own sync's gate.
func SyncOpenFile(id string) string { return SyncOpenPrefix + id }

// WriterLine records an import in SyncStartedFile before it writes: its
// service, the pid of the devopsy running it, and the service's state
// before (running: stopped to end a cut import, it is recorded for the
// next completing sync to start).
func WriterLine(service string, pid int, was string) string {
	return fmt.Sprintf("writer import %s %d %s", service, pid, cmp.Or(was, "none"))
}

// DoneLine records the copy's last write in SyncStartedFile.
func DoneLine(id string) string {
	return "done " + id
}

// Why an environment is marked (SyncIncompleteFile), the line's code: a
// copy cut, a holder killed before it decided (settled by the next
// lock-taker), a complete copy its project's finish child go refused,
// or an --import that did not complete (from its first write on); a
// restore's is IncompleteRestore. A sync's mark replaces an import's,
// never the reverse: from then on the data is partly a sync's.
const (
	IncompleteCopy    = "copy"
	IncompleteSettled = "settled"
	IncompleteFinish  = "finish"
	IncompleteImport  = "import"
)

// IncompleteLine is SyncIncompleteFile's content: since when (UTC, the
// first mark's: a later one keeps it), the parent's address (for an
// import, IncompleteImport, the service's name; for a restore,
// IncompleteRestore, the snapshot's id), the code and why, for people,
// and the op of the operation it marks (the activity's id, a sync's its
// id), tab separated.
func IncompleteLine(since, from, code, why, op string) string {
	return since + "\t" + from + "\t" + code + "\t" + why + "\t" + op + "\n"
}

// ParseMark reads IncompleteLine.
func ParseMark(s string) *Incomplete {
	f := strings.SplitN(strings.TrimRight(s, "\n"), "\t", 5)
	f = append(f, "", "", "", "", "")
	return &Incomplete{f[0], f[1], f[2], f[3], f[4]}
}

// Incomplete is a mark, parsed (ParseMark). Code is empty for a sync's
// files no holder settled (no mark yet).
type Incomplete struct{ Since, From, Code, Why, Op string }

// IsImport reports an import's mark: From is its service.
func (m *Incomplete) IsImport() bool { return m != nil && m.Code == IncompleteImport }

// IsRestore reports a restore's mark: From is its snapshot's id.
func (m *Incomplete) IsRestore() bool { return m != nil && m.Code == IncompleteRestore }

// ImportFixes are the ways out of an import of service that did not
// complete, ref the address as typed, child whether it has a parent: the
// import again from a complete file (on a child, or a sync), or
// --resolved to go on with the data as it is. Each with its command, for
// report's fixes and --say's (sayRemedies) alike.
func ImportFixes(ref, service string, child bool) []report.Remedy {
	fixes := []report.Remedy{
		report.Offer(report.Fix, "import it again, a complete file on its stdin:", envCommand(ref, "--import "+service)),
	}
	if child {
		fixes = append(fixes, report.Offer(report.Fix, "sync it from its parent:", envCommand(ref, "--sync")), ResetFix(ref))
	}
	resolved := envCommand(ref, "--import "+service+" --resolved")
	return append(fixes,
		report.Offer(report.Fix, "go on with the data as it is:", resolved),
		report.Offer(report.Fix, "fix it by hand, then go on with it:", envCommand(ref, "up -d --no-deps "+service), envCommand(ref, "--shell "+service), resolved))
}

// RestoreFixes are the ways out of a restore of snapshot that did not
// complete, ref the address as typed, child whether it has a parent: the
// same restore again (it empties and extracts everything again),
// another snapshot, a reset on a child. Each with its command.
func RestoreFixes(ref, snapshot string, child bool) []report.Remedy {
	fixes := []report.Remedy{
		report.Offer(report.Fix, "restore it again:", envCommand(ref, "--snapshots restore "+snapshot)),
		report.Offer(report.Fix, "its data alone, under the current release:", envCommand(ref, "--snapshots restore "+snapshot+" --no-code")),
		report.Offer(report.Fix, "another snapshot:", envCommand(ref, "--snapshots")),
	}
	if child {
		fixes = append(fixes, ResetFix(ref))
	}
	return fixes
}

// envCommand is devopsy @<ref> args, ref an environment's address as typed, its placeholder
// when "" (report.Devopsy).
func envCommand(ref, args string) report.Offered {
	return report.Devopsy(ref, report.EnvironmentPlaceholder, args)
}

// sayRemedies are rs as --say's words, for a script: each --fix or
// --hint, its text, then its commands, each double-quoted, so a shell
// variable in them expands.
func sayRemedies(rs ...report.Remedy) string {
	var words []string
	for _, r := range rs {
		words = append(words, SayFixFlag)
		if r.Hint {
			words[len(words)-1] = SayHintFlag
		}
		words = append(words, `"`+r.Text+`"`)
		for _, c := range r.Cmds {
			words = append(words, `"`+c+`"`)
		}
	}
	return strings.Join(words, " ")
}

// SeeHint is the command that shows what of ref (how it ends, whether
// it was taken) through flag (--log, --status, --snapshots).
func SeeHint(ref, what, flag string) report.Remedy {
	return report.Offer(report.Hint, "see "+what+":", envCommand(ref, flag))
}

// LogHint is the command that shows why what failed on ref failed.
func LogHint(ref string) report.Remedy { return SeeHint(ref, "why", "--log") }

// releaseFirst is the --say words of the way out of an environment with
// no release yet, t's first release: text says it, empty for "release it
// first:".
func releaseFirst(t *Target, text string) string {
	if text == "" {
		text = "release it first:"
	}
	return sayRemedies(report.Fix(text, "devopsy @"+HintAddress(t)+" --release"))
}

// ResetFix is the way out that starts a child over from its parent.
func ResetFix(ref string) report.Remedy {
	return report.Offer(report.Fix, "start it over from its parent (all its data goes, its shared/.env stays):", envCommand(ref, "--reset"))
}

// wipingGuard refuses a sync into t that is no reset over a reset cut in its wipe, refuse
// what ends it: only a reset gives its entries and volumes back before anything starts on
// them. Under the release lock, which the reset held: its file is a cut one's.
func (o *SyncOptions) wipingGuard(t *Target, result, refuse string) string {
	if o != nil && o.Reset {
		return ""
	}
	return wipingRefusal(t, "nothing changed", result, refuse)
}

// PushRefusedExit is a push's exit when it refused before writing anything, having said
// why (pushChecks): the operator's devopsy then says nothing more of it, and answers the
// holder PushRefused, which says only what it restores. Between devopsy's pieces only; a
// push interrupted exits 130, which the operator answers SyncCancel.
const PushRefusedExit = 79

// PushRefused is the operator's answer to a holder whose push refused (PushRefusedExit): an
// abort said already.
const PushRefused = "refused"

// WipingLeft is what a reset cut in its wipe left (SyncWipingFile), WipingSays the same of
// the environment ref.
const WipingLeft = "its containers may be gone and its data partly emptied, and only a reset completes it"

func WipingSays(ref string) string {
	return "@" + ref + " was being reset when it was cut: " + WipingLeft
}

// wipingRefusal is shell refusing a reset cut in its wipe ($base set), saying what does not
// happen (what), then running refuse, the activity's result set first where given (as
// markRefusal's); nothing when there is none.
func wipingRefusal(t *Target, what, result, refuse string) string {
	return `if [ -e "$base/` + SyncWipingFile + `" ]; then
` + resultFirst(result) + `  devopsy --say error "` + WipingSays(TypedAddress(t)) + `: ` + what + `" ` + sayRemedies(ResetFix(HintAddress(t))) + `
  ` + refuse + `
fi
`
}

// SyncFixes are a sync mark's ways out on the environment at ref (HintAddress): a sync, more, a
// reset.
func SyncFixes(ref string, more ...report.Remedy) []report.Remedy {
	fixes := append([]report.Remedy{report.Offer(report.Fix, "sync it again:", envCommand(ref, "--sync"))}, more...)
	return append(fixes, ResetFix(ref))
}

// syncFixes are SyncFixes as --say's words.
func syncFixes(t *Target, more ...report.Remedy) string {
	return sayRemedies(SyncFixes(HintAddress(t), more...)...)
}

// ReleaseSyncFix is the way out of a sync mark on the environment at ref for a release: one
// that syncs (a child's first release refuses --sync).
func ReleaseSyncFix(ref string) report.Remedy {
	return report.Offer(report.Fix, "release and sync it:", envCommand(ref, "--release-sync"))
}

// importFixes are ImportFixes as --say's words, the service the shell's
// $service.
func importFixes(t *Target, service string) string {
	return sayRemedies(ImportFixes(HintAddress(t), "$"+service, t.Parent != "")...)
}

// restoreFixes are RestoreFixes as --say's words, the snapshot the
// shell's $snapshot.
func restoreFixes(t *Target, snapshot string) string {
	return sayRemedies(RestoreFixes(HintAddress(t), "$"+snapshot, t.Parent != "")...)
}

// markRefusal is shell refusing on the environment's mark ($base set),
// then running refuse: an import's says which service and the ways out,
// a restore's which snapshot and its ways out, a sync's what syncFix
// says (--say's words, sayRemedies). what is what does not
// happen ("nothing released"). result, where given, is the activity's
// result (act_result), set before anything is said: a say that fails, the
// session gone, ends the script with it. Without a mark, nothing.
func markRefusal(t *Target, what, syncFix, result, refuse string) string {
	at := "@" + TypedAddress(t)
	says := func(kind string) string { return MarkSays(kind, "$mk_from", at, at+"'s data", what, IncompleteWhy) }
	return `if read_mark; then
` + resultFirst(result) + `  if [ "$mk_kind" = ` + IncompleteImport + ` ]; then
    devopsy --say error "` + says(IncompleteImport) + `" ` + importFixes(t, "mk_from") + `
  elif [ "$mk_kind" = ` + IncompleteRestore + ` ]; then
    devopsy --say error "` + says(IncompleteRestore) + `" ` + restoreFixes(t, "mk_from") + `
  elif [ -e "$base/` + SyncWipingFile + `" ]; then
    devopsy --say error "` + WipingSays(TypedAddress(t)) + `: ` + what + `" ` + sayRemedies(ResetFix(HintAddress(t))) + `
  else
    devopsy --say error "` + says(IncompleteCopy) + `" ` + syncFix + `
  fi
  ` + refuse + `
fi
`
}

// killedSays is shell after a devopsy on the server ended with the
// status in $<status>: killed by a signal (wasKilled), it said nothing of how it left the environment, so this
// says: a mark (its first write done) with the ways out, else, with
// nothing (non-empty), what it stopped started again in the current
// release, whatever the script's directory (settleSync), and nothing
// written. A failure of its own said so itself.
func killedSays(t *Target, projectName, status, nothing string) string {
	s := `if ` + wasKilled(status) + `; then
` + markRefusal(t, killed(status), syncFixes(t), "", ":")
	if nothing != "" {
		s += `if [ ! -e "$base/` + SyncIncompleteFile + `" ]; then
` + settleSync(projectName) + "  " + killedLine(status, "before its first write", nothing, "") + `fi
`
	}
	return s + "fi\n"
}

// wasKilled is shell, true when $<status>, a devopsy's exit on the server, says a signal
// ended it unawares (above 128: SIGKILL, the OOM killer), so it said nothing of how it left
// the environment. 130 is no kill: devopsy's own exit for an interrupt it noticed (failErr),
// whose outcome it said itself.
func wasKilled(status string) string {
	return `[ "$` + status + `" -gt 128 ] && [ "$` + status + `" -ne 130 ]`
}

// killed opens what every script says once the devopsy it ran was
// killed (its status in $<status>, above 128: SIGKILL, the OOM killer),
// which said nothing itself. killedLine is the line: when it was killed
// ("before its first write", or empty), what that left, and the command
// that finishes it, if any. The operator's side says the same when only
// ssh's 255 is left (cmd/devopsy's lostSays).
func killed(status string) string {
	return "its devopsy on the server was killed ($" + status + ")"
}

func killedLine(status, when, left, finish string) string {
	s := killed(status)
	if when != "" {
		s += " " + when
	}
	s = `devopsy --say error "` + s + `: ` + left + `"`
	if finish != "" {
		s += " " + sayRemedies(report.Fix("", finish))
	}
	return s + " || true\n"
}

// readMark is shell, in basePrelude, defining read_mark and read_activating, which read the
// environment's files of one tab separated line once, each field "" when the line lacks it,
// and fail without the file: read_mark the mark ($base set, SyncIncompleteFile,
// IncompleteLine) into mk_since, mk_from, mk_kind (its code) and mk_why, read_activating an
// activation's mark (ActivatingFile) into ra_id, ra_kind, ra_from and ra_snap. Every
// script reads either through them, never a cut of its own, but EnvStatus, which reads an
// activation's mark with a cut since it also runs without the prelude (a server's scripts,
// over each environment).
const readMark = `read_mark() {
  mk_since= mk_from= mk_kind= mk_why=
  [ -e "$base/` + SyncIncompleteFile + `" ] || return 1
  tab_l=$(head -n 1 "$base/` + SyncIncompleteFile + `" 2>/dev/null) || tab_l=
  tab_next; mk_since=$tab_f; tab_next; mk_from=$tab_f; tab_next; mk_kind=$tab_f; tab_next; mk_why=$tab_f
}
read_activating() {
  ra_id= ra_kind= ra_from= ra_snap=
  [ -f "$base/` + ActivatingFile + `" ] || return 1
  tab_l=$(head -n 1 "$base/` + ActivatingFile + `" 2>/dev/null) || tab_l=
  tab_next; ra_id=$tab_f; tab_next; ra_kind=$tab_f; tab_next; ra_from=$tab_f; tab_next; ra_snap=$tab_f
}
tab_next() { case $tab_l in *"	"*) tab_f=${tab_l%%	*}; tab_l=${tab_l#*	} ;; *) tab_f=$tab_l; tab_l= ;; esac; }
`

// IncompleteWhy is shell printing the mark's why and since, read_mark run, for a message.
const IncompleteWhy = `$mk_why (since $mk_since UTC)`

// MarkSays is what a refusal on an environment's mark says, by its kind (IncompleteImport,
// IncompleteRestore, else a sync's) and what it names (from: the service, the snapshot): its
// import or restore into into ("@vm1:prod", "" to name none), or a sync's in data's words
// ("@vm1:prod's data"), with nothing running on it until one completes, then what (what does
// not happen, "" for nothing) and, a sync's, why. In a script, from and why are shell
// ("$mk_from", IncompleteWhy); devopsy on the operator's machine says the same of the mark it
// read (remote.ParseMark).
func MarkSays(kind, from, into, data, what, why string) string {
	if into != "" {
		into = " into " + into
	}
	var s string
	switch kind {
	case IncompleteImport:
		s = "the import of " + from + into + " did not complete, and nothing runs on its data until one does"
	case IncompleteRestore:
		s = "the restore of snapshot " + from + into + " did not complete, and nothing runs on its data until one does"
	default:
		s = data + " is from a sync that did not complete, and nothing runs on it until one does"
	}
	if what != "" {
		s += ": " + what
	}
	if kind != IncompleteImport && kind != IncompleteRestore && why != "" {
		s += ": " + why
	}
	return s
}

// SyncCopied starts the line a sync's log gets, followed by the
// parent's address, once the copy went through, whatever the run step
// does after it (--status's last sync is SyncedFile's).
const SyncCopied = report.Prefix + "copied the data from @"

// SyncMarker starts the line the holder prints (on stderr: holders print
// on one stream), followed by the child's directory on its server
// ($base), a tab and the sync's id (SyncIDEnv), once the child is ready
// to be written.
const SyncMarker = report.Prefix + "ready for sync in "

// SyncIDEnv carries the sync's id, from the holder's marker, to the
// push and the child's side of its writes: a write claims the gate
// only when it names this sync (ClaimWriteScript), so one left over
// from an earlier sync never writes into a newer one.
const SyncIDEnv = "DEVOPSY_INTERNAL_SYNC_ID"

// SyncResetEnv set makes a sync a reset (--reset): the first write into
// the child wipes it first (--sync-services wipe). In PushScript's env it
// becomes --sync-push's reset argument; the push passes it on to the
// child's devopsy.
const SyncResetEnv = "DEVOPSY_INTERNAL_SYNC_RESET"

// SyncingInto is the line the holder of --sync prints on stderr: the
// release whose log the sync's is appended to.
var SyncingInto = regexp.MustCompile(regexp.QuoteMeta(report.Prefix) + `syncing into ([0-9]{14})`)

// ChildSSH are the options of the parent's sessions to the child (the
// receive, the spools and --sync-exec), with connectOptions as every
// session has them: the sync's key alone (IdentitiesOnly), no agent, a
// refused key failing at once instead of waiting for a password nobody
// can type, the child's host key checked against what its holder sent
// (under the sync's alias, whatever the port or address), and a child the
// parent cannot reach failing in seconds, not after the TCP timeout, with
// its services stopped meanwhile.
func ChildSSH() []string {
	opts := []string{"-o", "ForwardAgent=no", "-o", "BatchMode=yes"}
	if key := os.Getenv(SyncKeyFileEnv); key != "" {
		opts = append(opts, "-i", key, "-o", "IdentitiesOnly=yes", "-o", "HostKeyAlias="+SyncHostKeyAlias(os.Getenv(SyncIDEnv)),
			"-o", "UserKnownHostsFile="+os.Getenv(SyncKnownHostsEnv), "-o", "GlobalKnownHostsFile=/dev/null", "-o", "StrictHostKeyChecking=yes")
	}
	return append(opts, connectOptions()...)
}

// SyncKeyedEnv, in PushScript's env, makes the push take the sync's key on
// its stdin first (--sync-push's key word): a sync across servers.
const SyncKeyedEnv = "DEVOPSY_INTERNAL_SYNC_KEYED"

// SyncKeyFileEnv and SyncKnownHostsEnv are the push's files of the sync's
// key and of the child's host keys (cmd/devopsy's takeSyncKey), for its
// sessions to the child (ChildSSH).
const (
	SyncKeyFileEnv    = "DEVOPSY_INTERNAL_SYNC_KEY_FILE"
	SyncKnownHostsEnv = "DEVOPSY_INTERNAL_SYNC_KNOWN_HOSTS"
)

// UtilImage is devopsy's own image for what needs root on a host's files,
// built there from UtilDockerfile when missing: syncs' rsync, the tar of
// --export and --import, emptying mnt on --destroy, giving owners. Once
// older than UtilImageMaxAge it is built again, its base pulled and
// nothing cached (devopsy --util-image, wherever it is used): it runs as
// root on the data and serves rsync across servers, so its base floats
// on alpine:3 and gets its fixes within a week. Its tag changes with the
// Dockerfile's packages. It was devopsy-rsync until October 2026, then
// devopsy-util:1, :2, :3 and :4 (:3 added zstd, for snapshots, :4 acl, for the
// door's grants), then devopsy.internal/util:5, under the door's build host
// (images.DoorHost), so no project user's pull writes the name root runs:
// --gc removes UtilRepo's older tags (OldUtilTag), and hosts keep the
// older names until removed by hand.
const UtilImage = UtilRepo + ":5"

// UtilRepo is UtilImage's repository: every tag of it is devopsy's util
// image, this devopsy's or an older one's.
const UtilRepo = "devopsy.internal/util"

// OldUtilTag is whether ref, as docker image ls gives it, is a tag of
// UtilRepo other than UtilImage's: an older devopsy's util image, which no
// step of this devopsy runs, and --gc removes.
func OldUtilTag(ref string) bool {
	tag, ok := strings.CutPrefix(ref, UtilRepo+":")
	return ok && ref != UtilImage && tag != "<none>" && tag != "" && !strings.ContainsAny(tag, "@:/")
}

// UtilImageMaxAge is how old UtilImage may get before it is rebuilt.
const UtilImageMaxAge = 7 * 24 * time.Hour

// UtilImageFlag is the hidden flag that gets UtilImage ready on a host:
// built when missing, rebuilt when older than UtilImageMaxAge. Scripts
// call it before using the image (the receive script of a sync across
// servers); devopsy's own commands do the same in Go.
const UtilImageFlag = "--util-image"

// UtilDockerfile is UtilImage's Dockerfile, one line per element. GNU
// tar, find and chown, not busybox's: tar's --numeric-owner and
// --overwrite, find's -user and -group with numbers and -exec ... +,
// chown -h, as documented; zstd for snapshots' tars (Go's standard
// library has none, and devopsy takes no dependency for it); setfacl for
// what the door gives a project user back in its entries.
var UtilDockerfile = []string{"FROM alpine:3", "RUN apk add --no-cache rsync tar findutils coreutils zstd acl"}

// RsyncCopy is how a sync copies an entry of mnt, in UtilImage, on one
// server or across two: everything, owners as numbers, and what the
// parent lacks removed. --modify-window=-1 compares modification times
// to the nanosecond. Why: rsync skips a file whose size and time match,
// and by default its time to the second, so a datadir both sides wrote
// in the same second (the child's database stopping right before the
// parent's) kept the child's tablespace files under the parent's
// dictionary, a database that no longer opened its tables. --no-D takes
// back -a's -D: device nodes, FIFOs and sockets are never copied (an mnt
// import extracts none either, errMember in cmd/devopsy). Why: rsync as
// root makes them on the child's host, where bind mounts are not nodev,
// and --chown gave them to the entry's owner, a block device of the
// server's disk the raw disk for that UID. --sparse keeps holes holes
// (a database's punched pages), as a snapshot's tars do: written as
// zeros, a copy takes more disk than its source, past what a space
// check measured (du counts blocks); rsync 3.1.3 and later take it with
// --inplace (a file entry's).
var RsyncCopy = []string{"rsync", "-a", "--no-D", "--delete", "--numeric-ids", "--modify-window=-1", "--sparse"}

// StreamSpoolPrefix starts the name of a stream's spool file in an
// environment's directory ($base): what an export wrote, read by the
// import once complete. Without a target, --import's temporary file
// under .devopsy/ starts with it too. Every file a sync leaves in $base
// starts with .devopsy-sync.
const StreamSpoolPrefix = ".devopsy-sync.stream."

// StreamSpool is service's spool file for sync id in the environment
// directory base: one per sync, so an export that outlived its sync
// (its push killed outright) never writes into the next one's.
func StreamSpool(base, service, id string) string {
	return path.Join(base, StreamSpoolPrefix+service+"."+id)
}

// SyncInheritPending is a re-sync's inherited variables, in the child's
// environment directory ($base), named by the sync's id: written before
// the holder takes the lock, read in place of shared/inherit.env by
// everything the sync runs on the child (InheritPendingEnv), moved over it
// on go and removed on abort, so a failed copy leaves the child's
// variables as they were. One per sync: two syncs of a child at once never
// read or remove each other's, and finish removes any left
// (SyncInheritPrefix).
func SyncInheritPending(id string) string {
	return SyncInheritPrefix + id + ".env"
}

// SyncInheritPrefix starts every sync's SyncInheritPending.
const SyncInheritPrefix = ".devopsy-sync.inherit."

// SyncInheritPath is sync id's SyncInheritPending in the environment
// directory base.
func SyncInheritPath(base, id string) string {
	return path.Join(base, SyncInheritPending(id))
}

// InheritPendingEnv names the file devopsy reads in place of the
// release's inherit.env while a sync runs on the child (SyncInheritPath),
// when it exists: devopsy talking to devopsy.
const InheritPendingEnv = "DEVOPSY_INTERNAL_INHERIT_FILE"

// DotenvPendingEnv names the file devopsy reads in place of the
// project's .env (a release's shared/.env), when it exists: a --no-code
// restore --with-env checks its run step against the snapshot's
// variables before it puts them in place. devopsy talking to devopsy.
const DotenvPendingEnv = "DEVOPSY_INTERNAL_DOTENV_FILE"

// TargetPendingEnv names the file devopsy reads in place of the
// release's devopsy-target.env during a reload's checks
// (TargetReloadFile), when it exists: devopsy talking to devopsy.
const TargetPendingEnv = "DEVOPSY_INTERNAL_TARGET_FILE"

// Variables of a sync. DEVOPSY_SYNC_TO* and DEVOPSY_SYNC_SSH_PORT are
// --sync-push's own, set for it by the push session; the data capability
// gets SyncFromTargetEnv, SyncToTargetEnv and its side's
// lists (DataVolumesEnv, DataCustomEnv, DataStopEnv).
const (
	// SyncToEnv is the child's server, user@hostname as the parent's
	// server reaches it; empty when both are the same host.
	SyncToEnv = "DEVOPSY_SYNC_TO"
	// SyncSSHPortEnv is the port of SyncToEnv.
	SyncSSHPortEnv = "DEVOPSY_SYNC_SSH_PORT"
	// SyncToBaseEnv is the child's directory on its server, SyncToDirEnv
	// its current release's .devopsy/.
	SyncToBaseEnv = "DEVOPSY_SYNC_TO_BASE"
	SyncToDirEnv  = "DEVOPSY_SYNC_TO_DIR"
	// SyncToPathEnv is the child's path under the release root, on one server only: the
	// push copies into no other directory than that one (PushScript).
	SyncToPathEnv = "DEVOPSY_INTERNAL_SYNC_TO_PATH"
	// SyncToProjectEnv is the child's compose project, SyncToTargetEnv
	// its address.
	SyncToProjectEnv = "DEVOPSY_SYNC_TO_PROJECT"
	SyncToTargetEnv  = "DEVOPSY_SYNC_TO_TARGET"
	// SyncToTypedEnv and SyncToHintEnv are the child's address as typed (TypedAddress) and as a
	// hint names it (HintAddress), for what the sync says of the child and offers on it.
	SyncToTypedEnv = "DEVOPSY_INTERNAL_SYNC_TO_TYPED"
	SyncToHintEnv  = "DEVOPSY_INTERNAL_SYNC_TO_HINT"
	// SyncFromTargetEnv is the parent's address.
	SyncFromTargetEnv = "DEVOPSY_SYNC_FROM_TARGET"
	// SyncSameServerEnv is set on the child's side when the parent is on
	// its server (SyncOptions.SameServer), for SyncedFile.
	SyncSameServerEnv = "DEVOPSY_INTERNAL_SYNC_SAME_SERVER"
	// DataVolumesEnv and DataCustomEnv name a side's services copied as
	// devopsy.data.copy=volumes and custom (depends_on order), and
	// DataStopEnv what the operation stops on that side (cli.DataStops),
	// space-separated, for the data capability's actions (cli.DataLists).
	DataVolumesEnv = "DEVOPSY_DATA_VOLUMES"
	DataCustomEnv  = "DEVOPSY_DATA_CUSTOM"
	DataStopEnv    = "DEVOPSY_DATA_STOP"
	// SyncWatchEnv tells --sync-push that its stdin stays open for as
	// long as devopsy's push session lives: EOF means the session is gone,
	// and the push stops.
	SyncWatchEnv = "DEVOPSY_INTERNAL_SYNC_WATCH"
)

// SyncOptions make ActivateScript sync the parent's data into the new
// release before its run step.
type SyncOptions struct {
	// From is the parent's address.
	From string
	// ID is the sync's, chosen by the operator's devopsy: its pending
	// inherited variables are written before the holder runs.
	ID string
	// Images are the parent's data's windows (images.Set.ParentData), from
	// the preflight: checked before anything stops, taken over once the
	// copy is complete.
	Images string
	// Reset is a --reset's: the child's side knows it from its prepare
	// on (SyncResetEnv), as the push's devopsy does.
	Reset bool
	// Again is what the operator ran (--release, --release-sync, --sync,
	// --reset), which a refusal of the child's images
	// against the parent's data names with --accept-image (img's --again).
	Again string
	// SameServer: the parent is on the child's server (SyncSameServerEnv).
	SameServer bool
	// Key is the sync key's public blob, across servers (NewSyncKey): the
	// holder authorizes it once prepared (--sync-key), for the push's
	// sessions to the child, and removes it once it decided. It also
	// sends the child's host keys with its marker, for the push to check.
	Key string
	// ParentProjectUser: the parent's user is a project user. Both sides
	// of a sync are of one kind, project users or deploy users, or the
	// holder refuses before anything stops (KindsDiffer).
	ParentProjectUser bool
}

// envSets is shell succeeding when the file $2 sets the key $1 as the loader reads it
// (export, spaces, KEY: or KEY=).
const envSets = `env_sets() { [ -f "$2" ] && grep -Eq "^[[:space:]]*(export[[:space:]]+)?$1[[:space:]]*[=:]" "$2"; }
`

// sameServerExport exports SyncSameServerEnv on the child's side when the parent is on its
// server.
func (o *SyncOptions) sameServerExport() string {
	if o.SameServer {
		return "export " + SyncSameServerEnv + "=1\n"
	}
	return ""
}

// imagesExport exports the parent's data's windows for the child's img
// calls (images.SyncImagesEnv).
// againArg is img's --again for what the operator ran, "" when nothing
// says it.
func (o *SyncOptions) againArg() string {
	if o == nil || o.Again == "" {
		return ""
	}
	return "--again " + Quote(o.Again) + " "
}

// resetOr has the holder's check run under a reset whatever the parent's
// windows, and resetExport tells it it is one (exports, which sets it for
// the rest, comes after the disarm): its wipe lands on every data service,
// and what that derives is checked before anything stops
// (images.Set.CheckLanding).
func (o *SyncOptions) resetOr() string {
	if o != nil && o.Reset {
		return " || :"
	}
	return ""
}

func (o *SyncOptions) resetExport() string {
	if o != nil && o.Reset {
		return "export " + SyncResetEnv + "=1; "
	}
	return ""
}

// againFlags is againArg for --check-images.
func (o *SyncOptions) againFlags() []string {
	if o == nil || o.Again == "" {
		return nil
	}
	return []string{"--again", o.Again}
}

func (o *SyncOptions) imagesExport() string {
	return "export " + images.SyncImagesEnv + "=" + Quote(images.EncodeData(o.Images)) + "\n"
}

// exports sets the child side's sync variables, the sync's id and its
// pending inherited variables' file among them; t is the child.
func (o *SyncOptions) exports(t *Target) string {
	s := fmt.Sprintf("export %s=%s %s=%s %s=%s %s=%s %s=%s\n", SyncFromTargetEnv, Quote(o.From), SyncToTargetEnv, Quote(t.Address), SyncToTypedEnv, Quote(TypedAddress(t)), SyncToHintEnv, Quote(HintAddress(t)), SyncIDEnv, Quote(o.ID))
	s += "export " + InheritPendingEnv + "=\"$base\"/" + Quote(SyncInheritPending(o.ID)) + "\n"
	if o.Reset {
		s += "export " + SyncResetEnv + "=1\n"
	}
	if o.Key != "" {
		s += "export " + SyncKeyEnv + "=" + Quote(o.Key) + "\n"
	}
	parent := "no"
	if o.ParentProjectUser {
		parent = "yes"
	}
	return s + "export " + SyncParentKindEnv + "=" + parent + "\n"
}

// SyncParentKindEnv is yes when a sync's parent's user is a project user,
// no otherwise (SyncOptions.ParentProjectUser), for syncBlock's check.
const SyncParentKindEnv = "DEVOPSY_INTERNAL_SYNC_PARENT_PROJECT_USER"

// syncKinds refuses, before the prepare, a sync between a project user and
// a deploy user (KindsDiffer): status set, nothing stopped.
var syncKinds = `if [ -n "${` + SyncParentKindEnv + `:-}" ]; then
  if id -nG | tr ' ' '\n' | grep -qx ` + DoorGroup + `; then sync_me=yes; else sync_me=no; fi
  if [ "$sync_me" != "$` + SyncParentKindEnv + `" ]; then
    status=1
    if [ "$sync_me" = no ]; then
      devopsy --say error ` + Quote(KindsDiffer(true)) + ` ` + sayRemedies(KindsFix()) + ` || true
    else
      devopsy --say error ` + Quote(KindsDiffer(false)) + ` ` + sayRemedies(KindsFix()) + ` || true
    fi
  fi
fi
`

// SyncKeyEnv holds the sync key's public blob in the holder (SyncOptions.Key).
const SyncKeyEnv = "DEVOPSY_INTERNAL_SYNC_KEY"

// SyncHostKeysEnv holds the child's host keys for the push, as the
// holder's marker sends them ("<type> <blob>," each).
const SyncHostKeysEnv = "DEVOPSY_INTERNAL_SYNC_HOST_KEYS"

// HostKeysDirEnv is where a server's sshd host keys are read from, for
// the tests (/etc/ssh).
const HostKeysDirEnv = "DEVOPSY_INTERNAL_HOST_KEYS"

// hostKeys prints the server's sshd host keys, "<type> <blob>," each.
const hostKeys = `cat "${` + HostKeysDirEnv + `:-/etc/ssh}"/ssh_host_*_key.pub 2>/dev/null | awk 'NF >= 2 { printf "%s %s,", $1, $2 }'`

// SameMachineDirEnv is where a server keeps a sync's same-machine marker, for the tests
// (/dev/shm): memory, so on that machine alone, never in a home another server shares.
const SameMachineDirEnv = "DEVOPSY_INTERNAL_SAME_MACHINE"

// sameMachineDir is sync id's marker directory, as a script names it, or the script's refusal
// of an id that is no sync's (SyncIDPattern), ok false: the id names a directory the script
// removes, and a script for one server may hold an id another server sent.
func sameMachineDir(id string) (dir string, ok bool) {
	if !SyncIDPattern.MatchString(id) {
		return "devopsy --say error " + Quote("refused: "+id+" is no sync's id") + "\nexit 1\n", false
	}
	return `"${` + SameMachineDirEnv + `:-/dev/shm}"/devopsy-same.` + id, true
}

// SameMachineMark is what a sync's parent session adds when the two addresses do not resolve
// to one host: a directory of its own for sync id, its random content printed as a samemark
// line for the operator to compare, never on a command line. A directory there already is
// someone else's, so no marker, and no machine is taken for the parent's. Its own markers
// older than an hour go: a sync that failed before its push left them.
func SameMachineMark(id string) string {
	d, ok := sameMachineDir(id)
	if !ok {
		return d
	}
	return `find "${` + SameMachineDirEnv + `:-/dev/shm}" -maxdepth 1 -name 'devopsy-same.*' -user "$(id -u)" -mmin +60 -exec rm -rf {} + 2>/dev/null || :
if mkdir -m 700 ` + d + ` 2>/dev/null; then
  sm=$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')
  (umask 077 && printf '%s\n' "$sm" >` + d + `/m) && printf 'samemark\t%s\n' "$sm"
fi
`
}

// SameMachineProbe is the session to the child's address that prints sync id's marker and
// removes it: the same content means the same machine.
func SameMachineProbe(id string) string {
	d, ok := sameMachineDir(id)
	if !ok {
		return d
	}
	return "cat " + d + "/m 2>/dev/null || :\nrm -rf " + d + "\n"
}

// syncToOwn refuses a push on one server into another directory than the child's own, path
// under the release root ($root): a holder names it, and a child wrongly taken for the
// parent's machine would otherwise choose where the parent's server writes.
func syncToOwn(path string) string {
	return `[ "$` + SyncToBaseEnv + `" = "$root"/` + Quote(path) + ` ] || { devopsy --say error "the child's side named $` + SyncToBaseEnv + `, not its own directory: nothing synced"; exit 1; }
`
}

// SameMachineClear removes sync id's marker, the push's way on the parent's server.
func SameMachineClear(id string) string {
	d, ok := sameMachineDir(id)
	if !ok {
		return d
	}
	return "rm -rf " + d + "\n"
}

// ParseSameMark is the marker's content in a parent's check, "" with none.
func ParseSameMark(out string) string {
	for _, line := range strings.Split(out, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimRight(line, "\r"), "samemark\t"); ok {
			return v
		}
	}
	return ""
}

// KindsDiffer is the refusal of a sync between a project user and a
// deploy user, parentProjectUser the parent's side.
func KindsDiffer(parentProjectUser bool) string {
	if parentProjectUser {
		return "the parent's user is a project user and the child's is not: a sync copies between users of one kind, and a project user's data would drive the deploy user here"
	}
	return "the child's user is a project user and the parent's is not: a sync copies between users of one kind, and a project user would talk to the deploy user's push and rsync daemon there"
}

// KindsFix is the way across between kinds: through the operator.
func KindsFix() report.Remedy {
	return report.Fix("copy a service's data through " + vocab.Operator.Noun + " instead, the parent's --export of it piped into the child's --import")
}

// syncFinish defines sync_finish go|abort|partial, in the child's
// current release: on go, the pending inherited variables move into
// shared/inherit.env (which every release links), so what follows reads
// them there; otherwise they go. Then --sync-services finish, which
// starts what was stopped (not on partial) and runs the data
// capability's finish child. sync_fx is the last finish's exit: one
// that left services down exits non-zero, LeftDownFile naming them.
func syncFinish(projectName string) string {
	pending := `"$` + InheritPendingEnv + `"`
	shared := `"$base/shared/` + InheritFile + `"`
	return `sync_finish() {
  if [ "$1" = go ]; then
    if [ -f ` + pending + ` ]; then
      mv -Tf ` + pending + ` ` + shared + ` || return 1
    fi
  else
    rm -f ` + pending + `
  fi
  ` + devopsyCall(projectName, []string{"--sync-services", "finish"}, false) + ` "$1" || { sync_fx=$?; return "$sync_fx"; }
}
`
}

// syncPrepare readies the child's current release to be written:
// --sync-services prepare checks the custom services have an import,
// runs the data capability's prepare child and stops the child side's
// set (cli.DataStops). A failure sets $status and restores what it
// changed.
//
// release is an activation's: one with nothing current before it ($prev
// empty) tells prepare it is a first release, whatever containers an
// earlier one that failed left (an import's).
//
// From here until the services are restored, SIGPIPE is ignored
// (syncRestorePipe ends that): if devopsy goes away, a write to this
// session fails instead of killing what restores them.
func syncPrepare(projectName string, release bool) string {
	call := devopsyCall(projectName, []string{"--sync-services", "prepare"}, false)
	if release {
		call += ` $([ -n "$prev" ] || echo first)`
	}
	return `trap '' PIPE
` + call + ` || status=$?
if [ "$status" != 0 ]; then
  sync_finish abort || true
  devopsy --say error "preparing the sync failed ($status)" || true
fi
`
}

// syncDecision sets $sync_word from what the copy wrote (taken, the
// writers' record the holder took), the environment's mark (incomplete)
// and the answer ($reply): go, partial or abort.
func syncDecision(taken, incomplete string) string {
	return `  # A push that went through and wrote nothing (the parent's labels
  # copy nothing) is go: no data the labels cover is partial any more.
  sync_word=abort
  if grep -qx "` + DoneLine("$sync_id") + `" ` + taken + ` 2>/dev/null; then
    sync_word=go
  elif [ -e ` + taken + ` ]; then
    # Written in part: the copy was cut.
    sync_word=partial
  elif [ -e ` + incomplete + ` ]; then
    # Nothing written over an earlier sync's partial copy, whatever the
    # answer: only a sync that writes completes it.
    sync_word=partial
  elif [ "$reply" = go ]; then
    sync_word=go
  fi
`
}

// syncBlock is a sync's part on the child, in its current release with
// $status 0, the sync's variables exported (SyncOptions.exports): prepare
// (services stopped), the gate (SyncOpenFile) and the marker, the push's
// end (devopsy's answer, or none), then finish with what the files say
// was written; $status says how it went. failed says what a failure
// means here; release is an activation's, which may be a first release
// (syncPrepare). It sets sync_r, the sync's result where it decides one,
// and sync_step, the step it is in (prepare, copy, images, finish), for a
// holder's activity, never act_result or act_ph: an activation runs it at
// its own phase, and its outcome is the release's. A mark it writes goes
// through mark_write, with its note. cut is a holder's kind when a run step follows it: once its
// finish accepted the copy it writes the activating mark (ActivatingFile) of that kind, the
// current release ($id) and the parent, unless one names current already, and sets sync_cut;
// none in an activation, which has its own mark.
func syncBlock(projectName, failed string, release bool, cut string) string {
	open, started, taken, incomplete := `"$base/`+SyncOpenPrefix+`$sync_id"`, `"$base/`+SyncStartedFile+`"`, `"$base/`+SyncTakenFile+`"`, `"$base/`+SyncIncompleteFile+`"`
	// The sync's id, in the gate and in the copy's last write
	// (DoneLine).
	return syncFinish(projectName) + markWrite + timerStart("sync_t") + `sync_id=$` + SyncIDEnv + `
sync_r= sync_step= sync_fx=0 sync_cut= sync_left=
: >"$base/` + SyncHoldingFile + `"
` + syncKinds + `[ "$status" = 0 ] || sync_r=` + activity.ResultRefused + `
# Across servers, the host keys the push checks this server by, before
# anything stops.
if [ "$status" = 0 ] && [ -n "${` + SyncKeyEnv + `:-}" ]; then
  sync_hostkeys=$(` + hostKeys + `)
  if [ -z "$sync_hostkeys" ]; then
    status=1
    sync_r=` + activity.ResultRefused + `
    devopsy --say error "no ssh_host_*_key.pub in ${` + HostKeysDirEnv + `:-/etc/ssh}: the parent's server could not check it reaches this one: nothing changed" || true
  fi
fi
if [ "$status" = 0 ]; then
  sync_step=prepare
` + syncPrepare(projectName, release) + `  [ "$status" = 0 ] || sync_r=` + activity.ResultFailed + `
fi
# Across servers, the key the push reaches this side with, once prepared:
# without its gate open it does nothing. Failing, what was stopped comes back.
if [ "$status" = 0 ] && [ -n "${` + SyncKeyEnv + `:-}" ]; then
  sk_reset=-
  [ -z "${` + SyncResetEnv + `:-}" ] || sk_reset=reset
  devopsy ` + SyncKeyFlag + ` add "$sync_id" "$base" "$` + SyncToTargetEnv + `" "$sk_reset" "$` + SyncKeyEnv + `" || status=$?
  if [ "$status" != 0 ]; then
    sync_r=` + activity.ResultFailed + `
    sync_finish abort || true
    devopsy --say error "authorizing the sync's key failed ($status): nothing changed" || true
  fi
fi
if [ "$status" = 0 ]; then
  sync_step=copy
  printf '%s %s\n' "$` + SyncFromTargetEnv + `" "$sync_id" >` + open + `
` + syncWait() + `  # Closed first: a write that has not claimed it never starts (one
  # rename or the unlink wins), so nothing is written into what abort
  # restores.
  rm -f ` + open + `
  # The writers' record taken in one move: a write appending after it
  # finds no file and stops.
  mv -f ` + started + ` ` + taken + ` 2>/dev/null || true
` + syncDecision(taken, incomplete) + `  case "$reply.$sync_word" in
    go.go) ;;
    *.go) devopsy --say info "the copy had completed: going on with it" || true ;;
    *.partial)
      sync_r=` + activity.ResultFailed + `
      # Marked before the files go: a kill in between leaves one or
      # the other. A mark keeps the first one's time.
      read_mark || true
      sync_since=$mk_since
      [ -n "$sync_since" ] || sync_since=$(date -u '+%Y-%m-%d %H:%M:%S')
      sync_from=$(head -n 1 ` + taken + ` 2>/dev/null | cut -d' ' -f1) || true
      if [ -e ` + taken + ` ] && [ "$mk_kind" = ` + IncompleteRestore + ` ]; then
        # Over a restore's mark the mark stays the restore's: a sync's
        # would let a later sync clear it without copying every service
        # of the snapshot.
        devopsy --say error "the copy did not complete what the restore of snapshot $mk_from left: what it stopped stays down until a sync from a parent that copies every service of it, or a restore, completes, and ` + failed + `" || true
      elif [ -e ` + taken + ` ] && [ -e "$base/` + SyncWipingFile + `" ]; then
        devopsy --say error "the reset was cut while it wiped the data: its containers may be gone and its data partly emptied, only a reset completes it, and ` + failed + `" ` + sayRemedies(ResetFix("${"+SyncToHintEnv+":-$"+SyncToTargetEnv+"}")) + ` || true
        mark_write ` + IncompleteCopy + ` "$sync_since" "${sync_from:-$` + SyncFromTargetEnv + `}" "the reset from ${sync_from:-$` + SyncFromTargetEnv + `} was cut in its wipe"
      elif [ -e ` + taken + ` ]; then
        devopsy --say error "the copy was cut: the services it stopped stay down until a sync completes, and ` + failed + `" || true
        mark_write ` + IncompleteCopy + ` "$sync_since" "${sync_from:-$` + SyncFromTargetEnv + `}" "the copy from ${sync_from:-$` + SyncFromTargetEnv + `} was cut: the data is partly the parent's, partly what it was"
      elif [ "$mk_kind" = ` + IncompleteImport + ` ]; then
        devopsy --say error "nothing was copied, and the data is still from an import of $mk_from that did not complete: what it stopped stays down until a sync writes that service, and ` + failed + `" || true
      elif [ "$mk_kind" = ` + IncompleteRestore + ` ]; then
        devopsy --say error "nothing was copied, and the data is still from a restore of snapshot $mk_from that did not complete: what it stopped stays down until a sync writes every service of it, and ` + failed + `" || true
      else
        devopsy --say error "nothing was copied, and the data is still an earlier sync's that did not complete: the services stay down until a sync writes it, and ` + failed + `" ` + sayRemedies(report.Fix("if the parent no longer has that data, start the child over from it:", "devopsy @${"+SyncToHintEnv+":-$"+SyncToTargetEnv+"} --reset")) + ` || true
      fi
      ;;
    *)
      # Nothing written: the answer says why (cancel on an interrupt, read as abort; none, the
      # session gone).
      case $reply in
        ` + PushRefused + `)
          sync_r=` + activity.ResultRefused + `
          devopsy --say info "nothing was copied: what the sync stopped starts again, and ` + failed + `" || true ;;
        ` + SyncCancel + `)
          sync_r=` + activity.ResultCancelled + `
          devopsy --say info "interrupted before anything was copied: what the sync stopped starts again, and ` + failed + `" || true ;;
        *)
          sync_r=` + activity.ResultFailed + `
          [ -n "$reply" ] || sync_r=` + activity.ResultCancelled + `
          devopsy --say error "the copy from the parent failed before writing anything: restoring what was stopped, and ` + failed + `" || true ;;
      esac ;;
  esac
  # finish partial ends what the record names, then it goes.
  if [ "$sync_word" = go ]; then
    # The data is the parent's: so is its history of versions (img
    # sync-done, what lands it: images.Land), whatever the answer or
    # finish child go says, before finish starts the services on it.
    if [ -n "${` + images.SyncImagesEnv + `:-}" ]; then
      sync_step=images
      sd_why=
      if image_lock shared syncing; then
        sd_why=$(img sync-done "$base" "$rel") || status=$?
        image_unlock
      else
        # Past the copy: a failure as any other there, never a lock's give-up, which says
        # nothing changed.
        status=1
        sd_why="the server's images stayed held"
      fi
      if [ "$status" != 0 ]; then
        # Nothing runs on it (one policy: images.Landing).
        sd_why="the copy is complete, but ${sd_why:-its history did not land}"
        sync_r=` + activity.ResultFailed + `
        devopsy --say error "$sd_why ($status): the services stay down until a sync completes" || true
        mark_write ` + IncompleteFinish + ` "$(date -u '+%Y-%m-%d %H:%M:%S')" "$` + SyncFromTargetEnv + `" "$sd_why"
        sync_finish partial || true
      fi
    fi
    if [ "$status" = 0 ]; then
      sync_step=finish
      sync_finish go || status=$?
      # Its services not started again once the copy completed (LeftDownExit): the data is
      # the parent's, what stayed down in LeftDownFile, noted, and the sync goes on to its run
      # step (sync_left), after which the record's step starts what it still names
      # (startLeft, startedStep): the end names what stays down then, and a failure on the way
      # what the finish left down.
      case $status in
        0) ;;
        ` + strconv.Itoa(LeftDownExit) + `) act_left_down "$status" || true; status=0 sync_left=1 ;;
        *) sync_r=` + activity.ResultFailed + ` ;;
      esac
` + cutMark(cut) + `    fi
  else
    # A finish that fails after a refusal or a cancel ends the sync failed in its finish, as
    # the push's does: refused or cancelled says its restore went through. An earlier failure
    # keeps its own step.
    sync_finish "$sync_word" || case $sync_r in
      ` + activity.ResultRefused + `|` + activity.ResultCancelled + `) sync_r=` + activity.ResultFailed + ` sync_step=finish ;;
    esac
    status=1
  fi
  rm -f ` + taken + `
fi
# Decided: the key goes, nothing writes any more.
[ -z "${` + SyncKeyEnv + `:-}" ] || devopsy ` + SyncKeyFlag + ` remove "$sync_id" || true
rm -f "$base/` + SyncHoldingFile + `"
[ "$status" != 0 ] || ` + sayTook("sync_t", `"data synced"`) + syncRestorePipe
}

// cutMark is syncBlock's activating mark of a holder of kind cut whose run step follows ("" for
// none): written once its finish accepted the copy, before the taken record goes, so a kill
// before it leaves the sync's files, which the next settle marks, and a kill after it this mark
// (its run step perhaps not run); over an earlier holder's on current, which says nothing this
// one's would not, but never over an activation's, a restart's or a restore's naming current,
// each kept with its own fix.
func cutMark(cut string) string {
	if cut == "" {
		return ""
	}
	return `      if [ "$status" = 0 ] && { ! read_activating || [ "$ra_id" != "$id" ] || case $ra_kind in ` + strings.Join(ActivatingSyncKinds, "|") + `) true ;; *) false ;; esac; }; then
        printf '%s\t` + cut + `\t%s\t\n' "$id" "$` + SyncFromTargetEnv + `" >"$base/` + ActivatingFile + `" && sync_cut=1 || true
      fi
`
}

// markWrite is mark_write <code> <since> <from> <why>, the one way syncBlock marks the child's
// data (SyncIncompleteFile, its fields in its order, the sync's id its op), the marked note
// after it, in the operation of the script that runs the block (a holder's, a release's).
var markWrite = `mark_write() {
  printf '%s\t%s\t%s\t%s\t%s\n' "$2" "$3" "$1" "$4" "$sync_id" >"$base/` + SyncIncompleteFile + `" || return 0
  act_note ` + activity.KindMarked + ` --mark "$1" --parent "$3"
}
`

// SyncCancel is the operator's answer to a holder on an interrupt (runSyncSession): the holder
// reads it as abort, and where nothing was written, its sync ends cancelled.
const SyncCancel = "cancel"

// syncRestorePipe ends syncPrepare's SIGPIPE exemption, before the run
// step, which runs as release steps always do, and the sync's variables
// (SyncOptions.exports): the run and after steps are no sync's.
const syncRestorePipe = "trap - PIPE\nunset " + SyncFromTargetEnv + " " + SyncSameServerEnv + " " + SyncToTargetEnv + " " + SyncToTypedEnv + " " + SyncToHintEnv + " " + InheritPendingEnv + " " + SyncIDEnv + " " + SyncResetEnv + " " + images.SyncImagesEnv + "\n"

// syncWait prints the marker and reads devopsy's answer into $reply.
// Without one, devopsy is gone (interrupted, its connection lost): nobody
// reads this session any more, and a write to it would kill what restores
// the services, so the rest goes to a file in $base, with no token.
func syncWait() string {
	return `  ` + framedLines(SyncMarker+`$base	$sync_id	${sync_hostkeys:-}`) + ` || true
  reply=
  read -r reply <&3 || true
  if [ -z "$reply" ]; then
    sync_gone=1
    ` + trimSyncLog + `
    # The file is other users' to read: no token goes there.
    ` + ProofVar + `=
    exec >>"$base/.devopsy-sync.log" 2>&1
    devopsy --say warning "$(date -u '+%Y-%m-%d %H:%M:%S'): no answer from devopsy"
  fi
`
}

// SyncLogLines is how many lines .devopsy-sync.log keeps: appended to by
// every sync whose session went, it is cut to its last SyncLogLines
// before each append once longer. Two implementations of one rule: the
// holder's shell appends once its session went (trimSyncLog, with no
// devopsy of its own to ask), the push's and an import's devopsy from
// Go (cmd/devopsy's trimSyncLog).
const SyncLogLines = 1000

// trimSyncLog cuts .devopsy-sync.log to its last SyncLogLines lines once
// longer, $base set; never fails.
var trimSyncLog = fmt.Sprintf(`{ [ ! -f "$base/.devopsy-sync.log" ] || [ "$(wc -l <"$base/.devopsy-sync.log")" -le %d ] || { tail -n %d "$base/.devopsy-sync.log" >"$base/.devopsy-sync.log.tmp" && mv -f "$base/.devopsy-sync.log.tmp" "$base/.devopsy-sync.log"; }; } 2>/dev/null || true`, SyncLogLines, SyncLogLines)

// HolderScript is the child's side of --sync: under the child's release
// lock, in its current release, it prepares, prints the marker, waits for
// go or abort, finishes and runs the run step of the release
// (its own config's release:, --release-steps release run: what is
// deployed decides, never the checkout). o says where from (From, the
// parent's address). Its activity is the sync's or the reset's, its
// parent o.From, written into the script (SyncFromTargetEnv is exported
// only once it is disarmed), started before its lock: a lock given up is
// busy. kind is the job's (activity.KindSync or KindReset), what asked its waits too.
func HolderScript(t *Target, projectName string, o *SyncOptions, kind string) string {
	refuse := `{ act_checked $?; ` + saidOutcome("nothing changed") + `; exit "$act_cx"; }`
	s := "set -eu\n" + NoExit255 + basePrelude(t, kind) + `if ` + plainDir + `; then
  devopsy --say error "$base is a plain devopsy directory, not managed with releases: nothing to sync into"
  exit 1
fi
[ -d "$base/current/.devopsy" ] || { ` + noCurrentSays(t) + `; exit 1; }
` + activityHelpers(kind, t.Path) + `# The step syncBlock was in, or its result, where the script exits with none of its own.
act_pre_end() {
  [ -z "$act_r" ] || return 0
  if [ -n "${sync_r:-}" ]; then
    act_result "$sync_r" "$sync_step"
  elif [ -n "${sync_step:-}" ]; then
    act_ph=$sync_step
  fi
}
act_start --parent ` + Quote(o.From) + `
` + releaseImages(projectName, t) + watchSession(true) + releaseLock(false, false) + `exec 1>&2
# A child's first release failing while this waited takes current away.
[ -d "$base/current/.devopsy" ] || { act_result ` + activity.ResultRefused + `; devopsy --say error "$base has no current release any more: its release failed while this sync waited"; exit 1; }
` + o.wipingGuard(t, activity.ResultRefused, "exit 1") + `
id=$(readlink "$base/current"); id=${id#releases/}; id=${id%/` + CodeDir + `}
rel="$base/releases/$id"
act_ph=check
` + o.sameServerExport() + recoverFetch + startChecks(projectName, true, InheritPendingEnv+`="$base"/`+Quote(SyncInheritPending(o.ID))+" ", refuse, append([]string{"--sync"}, o.againFlags()...)...) + o.imagesExport() + `# Before anything stops, still armed: the child's data services'
# versions and tags must allow the parent's data (img sync-check), as
# their labels read with the pending inherited variables: an abort or a
# session gone meanwhile ends this, nothing stopped.
if [ -n "${` + images.SyncImagesEnv + `:-}" ]` + o.resetOr() + `; then
  image_lock shared syncing || exit $?
  sc=0
  (export ` + InheritPendingEnv + `="$base"/` + Quote(SyncInheritPending(o.ID)) + `; ` + o.resetExport() + `img_checked sync-check ` + o.againArg() + `"$rel") || sc=$?
  image_unlock
  # Its every refusal says "nothing changed" itself (CheckLanding).
  [ "$sc" = 0 ] || { ` + actChecked(`"$sc"`) + `; }
fi
# Armed only while it waits for the lock and its check, when
# nothing changed yet: a session gone then ends it; from here on it
# restores on its own. With a heartbeat, disarmed only on the session's
# next byte (waitBeat): a session that went silent while this waited
# ends it too, never noticed only once the services are stopped.
` + waitBeat(`{ act_result `+activity.ResultCancelled+`; devopsy --say error "the session ended while this waited for the release lock or its check: nothing changed"; exit 1; }`) + `# A holder its watcher ended while it waited leaves its .fired.
rm -f "$ws_armed.off" "$base"/.devopsy-watch.*.fired
devopsy --say info "syncing into $id"
` + o.exports(t) + `cd "$base/current"
status=0
act_ph=run
# A left-down file is a finish's of this holder alone: one an earlier holder, killed before it
# read its own, left goes first (the release lock is held exclusively).
rm -f "$base/` + LeftDownFile + `"
` + syncBlock(projectName, "the run step does not run", false, kind) + `# The sync's result, as syncBlock decided it. Services a finish it did not accept left down
# (LeftDownFile, read only when that finish exited non-zero) are noted, and it ends failed in
# its finish, never cancelled or refused; the run step does not run. One that accepted the copy
# noted them already and goes on (sync_left).
if [ "$sync_fx" != 0 ] && [ -e "$base/` + LeftDownFile + `" ]; then
  act_left_down ` + strconv.Itoa(LeftDownExit) + ` || true
  sync_r=` + activity.ResultFailed + ` sync_step=finish
fi
[ -z "$sync_r" ] || act_result "$sync_r" "$sync_step"
[ "$status" = 0 ] || exit "$status"
rs=0
`
	// What the finish left down, once the run step went through (a run step need not up every
	// service), or with none: the record's one step (startLeft), the end naming what still
	// stays down. Never after a failed run step, whose own end says what it left. What it
	// leaves down is the record's, which the next settle starts, mark or none.
	left := `if [ "$rs" = 0 ] && [ -n "$sync_left" ]; then
  ` + startedStep(t, "the "+kind, "start-left", `(cd "$base/current" && `+devopsyCall(projectName, []string{"--sync-services", "start-left"}, false)+`)`, "rs=1") + `fi
`
	end := leftDownEnd(t, "the "+kind+" went through", 1) + `exit "$rs"
`
	// The run step goes on whatever happens to the session, after
	// the copy: --log shows the copy's lines in their place.
	s += followOutput(`"$base/releases/$id"`, ServerLogFile)
	s += devopsyCall(projectName, []string{"--release-steps", "release", "run"}, false) + " || " + stepFailed("rs") + "\n"
	// An activation cut off past its switch has had its run step now, the one it skipped, as
	// has this holder (its own mark), once it went through, before the record's step: a kill
	// there leaves the record, never a mark of a run step that ran. A run step that failed
	// while Docker does not answer leaves it all as cut, as an activation's failure path does;
	// one that failed otherwise is said and ended, its own mark removed, as that path removes
	// its own, since the mark means cut wherever it is read.
	s += ranStep(t, "rs", `"$id"`, "the run step failed ($rs) and Docker does not answer: the "+kind+" is left as one cut off past its copy",
		`[ -z "$sync_cut" ] || rm -f "$base/`+ActivatingFile+`"
`)
	// A failed run step is said here: the operator would otherwise say only that the sync failed.
	// What its finish left down is read again first, never started, for its end and its words,
	// with the way to start it, as the left-down end says it (leftDownEnd): the run step may
	// have started some of it; one not read keeps the finish's names.
	failedSaid := `devopsy --say error "the ` + kind + `'s run step failed ($rs) after its copy" "what the run step started still runs"`
	s += `if [ "$rs" != 0 ]; then
  act_result ` + activity.ResultLiveStepFailed + ` run
  if [ -z "$sync_left" ]; then
    :
  elif (cd "$base/current" && ` + devopsyCall(projectName, []string{"--sync-services", "still-down"}, false) + `); then
    act_down=
  elif [ "$?" = ` + strconv.Itoa(LeftDownExit) + ` ]; then
    act_down=$(tr '\n' ' ' <"$base/` + LeftDownFile + `" 2>/dev/null)
    rm -f "$base/` + LeftDownFile + `"
  fi
  if [ -n "$act_down" ]; then
    ` + failedSaid + ` "` + namesSaid("act_down") + `, which the sync stopped, did not start again" ` + sayRemedies(report.Fix("to start what is still down:", "devopsy @"+HintAddress(t)+" up -d"), LogHint(HintAddress(t))) + ` || true
  else
    ` + failedSaid + ` ` + sayRemedies(LogHint(HintAddress(t))) + ` || true
  fi
fi
` + left
	// What ran on the data, as after a release's run step.
	s += "img ran \"$base\" \"$rel\" || true\n"
	return s + end
}

// syncSourceLock takes the locks a read of a live environment's data
// holds (PushScript, ExportScript): its release lock shared (a release
// waits) and its sync lock exclusively (each stops and restores what the
// environment's labels say, so two at once would restore them under the
// other). On fd 5, as in every script holding it.
func syncSourceLock() string {
	return releaseLock(true, false) + syncLock("another sync from ${env_on:-$base}", "")
}

// PushScript is the parent's side of a sync: under a shared hold of the
// parent's release lock (a release of the parent waits) and an exclusive
// one on its sync lock (other syncs from it wait: each push stops and
// restores the parent's services from their state, so two at once would
// restore them under the other's copy), devopsy --sync-push
// in its current release, with env (the DEVOPSY_SYNC_* variables).
func PushScript(p *Target, projectName string, env map[string]string) string {
	keys := make([]string, 0, len(env))
	push := []string{"--sync-push"}
	for _, word := range []struct{ env, word string }{{SyncResetEnv, "reset"}, {SyncKeyedEnv, "key"}} {
		if _, ok := env[word.env]; ok {
			push = append(push, word.word)
		}
	}
	for k := range env {
		if k != SyncResetEnv && k != SyncKeyedEnv {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	exports := ""
	for _, k := range keys {
		exports += " " + k + "=" + Quote(env[k])
	}
	// The sync's marker goes (SameMachineMark): the push runs on the parent's server.
	clear := ""
	if id := env[SyncIDEnv]; id != "" {
		clear = SameMachineClear(id)
	}
	// On one server, into the child's own directory and no other, whatever its holder said.
	own := ""
	if to, ok := env[SyncToPathEnv]; ok {
		own = syncToOwn(to)
	}
	// Its refusals before anything is written say why and exit PushRefusedExit, as pushChecks'.
	refused := fmt.Sprint("exit ", PushRefusedExit)
	return "set -eu\n" + basePrelude(p, activity.KindPush) + clear + `[ -d "$base/current/.devopsy" ] || { devopsy --say error "the parent $base has no current release"; ` + refused + `; }
` + syncSourceLock() + markRefusal(p, "nothing synced from it", syncFixes(p), "", refused) + `if [ -e "$base/` + SyncStartedFile + `" ] || [ -e "$base/` + SyncTakenFile + `" ]; then
  devopsy --say error "the parent $base holds data from a sync that did not complete" ` + sayRemedies(report.Fix("sync it first:", "devopsy @"+HintAddress(p)+" --sync")) + `
  ` + refused + `
fi
cd "$base/current"
export` + exports + "\n" + own + devopsyCall(projectName, push, true) + "\n"
}

// ExportScript writes service's data to stdout (devopsy --export), in the
// target's current release under a shared hold of its release lock (a
// release waits, as for a sync's push) and an exclusive one on its sync
// lock: a push from this environment stops and restores services as an
// export does.
func ExportScript(t *Target, projectName, service string) string {
	return "set -eu\n" + basePrelude(t, activity.KindExport) + `[ -d "$base/current/.devopsy" ] || { devopsy --say error "$base has no current release: nothing to export"; exit 1; }
if [ -e "$base/` + SyncStartedFile + `" ] || [ -e "$base/` + SyncTakenFile + `" ]; then
  # A sync's holder killed before it decided left its files: settled into
  # a mark first, which needs the lock exclusively, so the export warns
  # that the data is a partial copy (its shared hold could not settle it).
  ` + strings.ReplaceAll(releaseLock(false, false), "\n", "\n  ") + settleSync(projectName) + `  exec 9>&-
fi
` + syncSourceLock() + `cd "$base/current"
` + devopsyCall(projectName, []string{"--export", service}, true) + "\n"
}

// ImportEndEnv carries the line devopsy @<target> --import appends to the
// data once its own stdin ended cleanly: the server's devopsy --import
// requires it at the end of what it read, and takes it off. A session cut
// halfway reaches the server as a plain EOF, which alone would pass for
// complete data.
const ImportEndEnv = "DEVOPSY_INTERNAL_IMPORT_END"

// ImportScript replaces service's data with stdin (devopsy --import), in
// the target's current release under its release lock, as a sync holds it.
// end is what the data must end with (ImportEndEnv). A mark refuses
// before devopsy reads stdin, so a dump is never sent only to be refused:
// a sync's (only a sync completes it), a restore's (only a restore
// does), and an import's of another service (only its own completes it). While it holds the lock, SyncImportingFile
// says an import runs (ImportRunning). accept are the services
// --accept-image named (ImagesAcceptEnv), space separated: an mnt
// import whose export recorded an image its data never ran is refused
// otherwise.
func ImportScript(t *Target, projectName, service, end, accept string) string {
	acceptLine := ""
	if accept != "" {
		acceptLine = "export " + ImagesAcceptEnv + "=" + Quote(accept) + "\n"
	}
	return "set -eu\n" + basePrelude(t, activity.KindImport) + `[ -d "$base/current/.devopsy" ] || { devopsy --say error "$base has no current release" ` + releaseFirst(t, "") + `; exit 1; }
` + releaseLock(false, false) + lockedGate(false, "") + `cd "$base/current"
: >"$base/` + SyncImportingFile + `"
trap 'rm -f "$base/` + SyncImportingFile + `"' EXIT
` + settleSync(projectName) + `if read_mark; then
  if [ "$mk_kind" = ` + IncompleteRestore + ` ]; then
    devopsy --say error "the restore of snapshot $mk_from into @` + TypedAddress(t) + ` did not complete, and only a restore completes it: nothing imported" ` + restoreFixes(t, "mk_from") + `
    exit 1
  elif [ "$mk_kind" != ` + IncompleteImport + ` ]; then
    devopsy --say error "@` + TypedAddress(t) + `'s data is from a sync that did not complete, and only a sync completes it: nothing imported: ` + IncompleteWhy + `" ` + syncFixes(t) + `
    exit 1
  elif [ "$mk_from" != ` + Quote(service) + ` ]; then
    devopsy --say error "the import of $mk_from into @` + TypedAddress(t) + ` did not complete, and only $mk_from can be imported until one does: nothing imported" ` + importFixes(t, "mk_from") + `
    exit 1
  fi
fi
export ` + ImportEndEnv + "=" + Quote(end) + "\n" + acceptLine + devopsyCall(projectName, []string{"--import", service, "--yes"}, false) + ` || {
  im_status=$?
  set +e
  # A devopsy killed outright wrote no end: its operation is ended cut
  # first, before any note of what follows.
  if ` + wasKilled("im_status") + `; then
` + indent(ActivitySweep, "    ") + `  fi
  # A devopsy killed outright leaves its spool too, which only the next
  # import, --resolved or sync would remove.
  rm -f "$base/` + StreamSpoolPrefix + `"` + Quote(service) + `.*
  # Past its mark nothing else stops what runs on the data: a release is
  # refused before anything would, so only the next import of the service.
  if ` + wasKilled("im_status") + ` && read_mark && [ "$mk_kind" = ` + IncompleteImport + ` ]; then
    ` + devopsyCall(projectName, []string{"--sync-services", "end-import", service}, false) + ` || devopsy --say warning "ending the import failed ($?): what ran on its data may still run"
  fi
` + killedSays(t, projectName, "im_status", "nothing imported") + `  exit "$im_status"
}
`
}

// settleNeeded succeeds when something killed outright left what
// --sync-services settle settles ($base set): a sync's record, claimed or
// taken, or its gate alone (its key would answer while it stays), a
// take's or an operation's recorded stops, the services a finish go
// could not make, or a sync's facts (its sync and first lines) a holder
// killed outright left in the record.
var settleNeeded = `{ [ -e "$base/` + SyncStartedFile + `" ] || [ -e "$base/` + SyncTakenFile + `" ] || ls "$base"/` + SyncOpenPrefix + `* >/dev/null 2>&1 || grep -q -e '^snapshot ' -e '^stop ' -e '^make ' -e '^sync ' -e '^first$' "$base/` + SyncStateFile + `" 2>/dev/null; }`

// ResolvedCheckScript is --import <service> --resolved's first session,
// read-only: "importing" while an import holds the lock, "settle" for
// a sync's files no holder decided on (the next lock-taker makes them a
// sync's mark), the mark's line ("mark", a tab and the line) and the
// record's stop lines as "stop <service>" (SyncStateFile), for the operator's
// prompt. It never waits for the lock.
func ResolvedCheckScript(t *Target) string {
	return "set -eu\n" + basePrelude(t, "") + `[ -d "$base/current/.devopsy" ] || { devopsy --say error "$base has no current release: nothing to resolve"; exit 1; }
if ` + ImportRunning + `; then echo importing; fi
if { [ -e "$base/` + SyncStartedFile + `" ] || [ -e "$base/` + SyncTakenFile + `" ]; } && ! ` + LockBusy + `; then echo settle; fi
if [ -e "$base/` + SyncIncompleteFile + `" ]; then printf 'mark\t%s\n' "$(cat "$base/` + SyncIncompleteFile + `")"; fi
awk '$1 == "stop" && NF == 3 { print "stop " $2 }' "$base/` + SyncStateFile + `" 2>/dev/null || true
`
}

// ResolvedScript is --import <service> --resolved's second session: under
// the release lock, a killed holder's sync settled first (its mark is a
// sync's then), devopsy --import <service> --resolved --yes in the
// current release, which checks the mark again, ends a writer a killed
// devopsy left, starts what the import kept down and only then removes
// the mark and the record.
func ResolvedScript(t *Target, projectName, service string) string {
	return "set -eu\n" + basePrelude(t, activity.KindImportResolved) + `[ -d "$base/current/.devopsy" ] || { devopsy --say error "$base has no current release: nothing to resolve"; exit 1; }
` + releaseLock(false, false) + `cd "$base/current"
` + settleSync(projectName) + `rv_status=0
` + devopsyCall(projectName, []string{"--import", service, "--resolved", "--yes"}, false) + ` || rv_status=$?
# Killed (SIGKILL, the OOM killer), it said nothing: the mark stays, what
# it started perhaps running under it.
if ` + wasKilled("rv_status") + `; then
  ` + killedLine("rv_status", "", "the import of "+service+" is not resolved, its mark still there and what it started perhaps running", "devopsy @"+HintAddress(t)+" --import "+service+" --resolved") + `fi
exit "$rv_status"
`
}

// SyncStateFile is the record of what a sync, an import or a snapshot
// stopped, in the environment's directory (cmd/devopsy's syncRecord):
// "stop <service> <stopper>" lines, what restoring brings back and what
// --resolved names, by the record id of the operation that stopped it; "own <sync id> <service>" for what a sync stopped itself,
// "snapshot <id> <service>" for a take's or a release snapshot's stops,
// "writer <pgid> [down]" for an import's writer, and "first" for a
// child's first release.
const SyncStateFile = ".devopsy-sync.services"

// CurrentExistsScript prints "current" when the target has a current
// release, else "none": whether a release is its first, and whether a
// parent was released. Then "incomplete", a tab and the mark's line when
// a sync, an import or a restore left its data partial
// (SyncIncompleteFile; "incomplete" alone for a sync's files no holder
// settled), "importing" while an import runs, DataCopyFeature when the
// server's devopsy has it (a release that does not sync refuses before
// uploading, and one that syncs on a server without it). extra are needs
// to check besides the script's own (the push's, for a parent).
func CurrentExistsScript(t *Target, extra []string) string {
	return currentExists(t, "", extra)
}

// currentExists is CurrentExistsScript, asked by asked (basePrelude): a script built on it that
// waits names what asked.
func currentExists(t *Target, asked string, extra []string) string {
	needs := ""
	if len(extra) > 0 {
		needs = needsEnv + `="${` + needsEnv + `:-} ` + strings.Join(extra, " ") + `"` + "\n"
	}
	return "set -eu\n" + needs + basePrelude(t, asked) + `if [ -d "$base/current/.devopsy" ]; then echo current; else echo none; fi
` + IncompleteCheck + `
if ` + WipingCut + `; then echo wiping; fi
if ` + ImportRunning + `; then echo importing; fi
case "$server_features" in *" ` + DataCopyFeature + ` "*) echo ` + DataCopyFeature + ` ;; esac
if id -nG | tr ' ' '\n' | grep -qx ` + DoorGroup + `; then echo projectuser; fi
[ -z "$(` + hostKeys + `)" ] || echo hostkeys
`
}

// ParentCheckScript is CurrentExistsScript for a sync's parent, then its
// data's windows (images.Set.ParentData: lines starting data and ran),
// which the child's side checks and takes over (images.SyncImagesEnv),
// and the keys its inherit: names (inheritKeys). asked is the job's kind (basePrelude).
func ParentCheckScript(t *Target, projectName, asked string, extra []string) string {
	return currentExists(t, asked, extra) + releaseImages(projectName, t) + `if [ -d "$base/current/.devopsy" ]; then
  pc_rel=$(readlink "$base/current")
  img data "$base" "$base/${pc_rel%/` + CodeDir + `}"
fi
` + inheritKeys
}

// ParentInheritScript is CurrentExistsScript for --inherit's parent, then
// the keys its inherit: names (inheritKeys). asked is the job's kind (basePrelude).
func ParentInheritScript(t *Target, asked string) string {
	return currentExists(t, asked, nil) + inheritKeys
}

// InheritTakesWord is --release-inherit's word for the keys a release takes from its parent
// (ReleaseInherits), not those it passes on.
const InheritTakesWord = "takes"

// releaseInherit is shell setting the variable named v to the keys the current release's
// devopsy --release-inherit prints, with word (InheritTakesWord, or "" for what it passes on),
// one space between them: a plain assignment, so a devopsy that fails ends a set -e script there,
// never taken for a release that names nothing. In a script that checked $base/current exists.
func releaseInherit(v, word string) string {
	args := []string{"--release-inherit"}
	if word != "" {
		args = append(args, word)
	}
	return v + `=$(cd "$base/current" && devopsy ` + strings.Join(args, " ") + `)
` + v + `=$(printf '%s ' $` + v + `)
`
}

// noCurrentSays refuses a sync into t, whose $base has no current release, with the ways to
// make one.
func noCurrentSays(t *Target) string {
	return `devopsy --say error "$base has no current release" ` + sayRemedies(report.Fix("release it, which syncs on its own:", "devopsy @"+HintAddress(t)+" --release"), report.Fix("release it without the data, then sync it:", "devopsy @"+HintAddress(t)+" --release-no-sync", "devopsy @"+HintAddress(t)+" --sync"))
}

// inheritKeys prints an inherit line for each key the inherit: of the
// current release names (--release-inherit), if there is one: what is
// deployed decides, never the operator's checkout, which could otherwise
// take any variable of the parent's into a child.
var inheritKeys = `if [ -d "$base/current/.devopsy" ]; then
  ` + releaseInherit("pc_keys", "") + `  for k in $pc_keys; do printf 'inherit\t%s\n' "$k"; done
fi
`

// ToolVar says whether name is one a tool on the host reads from its own environment, known to
// change how it runs: what another server writes for this one (a child's copy of its parent's
// .env, its inherited variables) never sets one, since it reaches the process environment
// devopsy gives docker, compose and the host's steps, and DOCKER_CONFIG or DOCKER_HOST there
// runs what that server names as this one's user. A list of names known, never a boundary:
// what the project's own commands read of those variables is the feature. Exact names where
// projects use a prefix themselves (an app's AWS_ACCESS_KEY_ID, GIT_REPO).
func ToolVar(name string) bool {
	for _, p := range toolVarPrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return toolVars[name]
}

// toolVarPrefixes are whole families a tool owns: Docker's CLI, compose, buildx and BuildKit,
// devopsy's own, the dynamic loader (LD_PRELOAD, LD_LIBRARY_PATH), bash (BASH_ENV,
// BASH_FUNC_*), OpenTelemetry's exporters, which compose and buildx read, and git's config
// pairs (GIT_CONFIG_COUNT, GIT_CONFIG_KEY_<n>).
var toolVarPrefixes = []string{"DOCKER_", "COMPOSE_", "BUILDX_", "BUILDKIT_", "DEVOPSY_", "LD_", "BASH_", "OTEL_", "GIT_CONFIG"}

// toolVars are single names, by who reads them.
var toolVars = func() map[string]bool {
	m := map[string]bool{}
	for _, group := range [][]string{
		// The shells: sh and bash, their startup and their options (SHELLOPTS=xtrace with a
		// command in PS4 runs it at each line).
		{"PATH", "HOME", "SHELL", "ENV", "IFS", "SHELLOPTS", "BASHOPTS", "PS4", "CDPATH", "GLOBIGNORE", "ZDOTDIR"},
		// glibc's unsecure list beside LD_*, what it ignores in a setuid program.
		{"GCONV_PATH", "GETCONF_DIR", "GLIBC_TUNABLES", "HOSTALIASES", "LOCALDOMAIN", "LOCPATH", "MALLOC_ARENA_MAX", "MALLOC_ARENA_TEST",
			"MALLOC_MMAP_MAX_", "MALLOC_MMAP_THRESHOLD_", "MALLOC_PERTURB_", "MALLOC_TOP_PAD_", "MALLOC_TRACE", "MALLOC_TRIM_THRESHOLD_",
			"NIS_PATH", "NLSPATH", "RESOLV_HOST_CONF", "RES_OPTIONS", "TMPDIR", "TZDIR"},
		// Go's runtime, net/http and crypto/x509, in docker's CLI, compose, buildx and devopsy:
		// the proxy a registry's traffic goes through and the authorities it trusts.
		{"GODEBUG", "GOTRACEBACK", "GOMAXPROCS", "GOMEMLIMIT", "GOGC",
			"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "all_proxy", "no_proxy", "SSL_CERT_FILE", "SSL_CERT_DIR"},
		// ssh and git as the steps and devopsy run them.
		{"SSH_AUTH_SOCK", "SSH_ASKPASS", "SSH_ASKPASS_REQUIRE", "GIT_SSH", "GIT_SSH_COMMAND", "GIT_ASKPASS", "GIT_EXEC_PATH", "GIT_DIR", "GIT_WORK_TREE", "GIT_TEMPLATE_DIR",
			"GIT_PROXY_COMMAND", "GIT_EXTERNAL_DIFF", "GIT_PAGER"},
		// OpenSSL's config and modules (a provider loaded by curl and ssh), curl's and wget's
		// startup files, gpg's home (its agent-program), D-Bus's address (unixexec:).
		{"OPENSSL_CONF", "OPENSSL_MODULES", "CURL_HOME", "WGETRC", "GNUPGHOME", "DBUS_SESSION_BUS_ADDRESS"},
		// Where tools find their config, a credential helper's among them (credential_process).
		{"XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME", "XDG_RUNTIME_DIR", "AWS_CONFIG_FILE", "AWS_SHARED_CREDENTIALS_FILE"},
		// What tar, rsync and a pager run or read.
		{"TAR_OPTIONS", "RSYNC_RSH", "RSYNC_CONNECT_PROG", "LESSOPEN", "LESSCLOSE", "PAGER", "EDITOR", "MANPAGER", "SYSTEMD_PAGER"},
		// An interpreter's hooks, for a step or a capability in one.
		{"PYTHONPATH", "PYTHONSTARTUP", "PYTHONHOME", "PYTHONUSERBASE", "PYTHONWARNINGS", "PERL5OPT", "PERL5LIB", "PERLLIB", "NODE_OPTIONS", "NODE_PATH",
			"RUBYOPT", "RUBYLIB", "GEM_HOME", "BUNDLE_GEMFILE", "JAVA_TOOL_OPTIONS", "PHPRC", "PHP_INI_SCAN_DIR", "LUA_INIT", "DOTNET_STARTUP_HOOKS",
			"MAKEFILES", "CLOUDSDK_PYTHON"},
	} {
		for _, n := range group {
			m[n] = true
		}
	}
	return m
}()

// ParseInherit is the keys in ParentCheckScript's or
// ParentInheritScript's output, each once.
func ParseInherit(out string) []string {
	var keys []string
	for _, line := range strings.Split(out, "\n") {
		// A name alone: the source's server answers, and its keys reach the child's scripts.
		if k, ok := strings.CutPrefix(strings.TrimRight(line, "\r"), "inherit\t"); ok && VarNameRe.MatchString(k) && !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
	}
	return keys
}

// ParseParentData is the parent's data's windows in ParentCheckScript's
// output (images.Set.ParentData's lines).
func ParseParentData(out string) string {
	var b strings.Builder
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "data\t") || strings.HasPrefix(line, "ran\t") {
			b.WriteString(strings.TrimRight(line, "\r") + "\n")
		}
	}
	return b.String()
}

// ClaimWriteScript claims the right to write into the child at base for
// sync id, before the first write (its SyncOpenFile renamed to
// SyncStartedFile), or fails: its holder decided already.
func ClaimWriteScript(base, id string) string {
	open, started := Quote(path.Join(base, SyncOpenFile(id))), Quote(path.Join(base, SyncStartedFile))
	mine := `[ "$(head -n 1 ` + started + ` 2>/dev/null | cut -d' ' -f2)" = ` + Quote(id) + ` ]`
	return "mv -f " + open + " " + started + " 2>/dev/null || " + mine + " || { devopsy --say error \"the child's side ended already (" + base + "): nothing copied\"; exit 1; }\n"
}

// Current is CurrentExistsScript's output: Mark nil without one (Code
// empty for a sync's files no holder settled), Importing while an import
// runs, DataLabels whether the server's devopsy has DataCopyFeature.
type Current struct {
	Current, Importing, DataLabels bool
	// Wiping: a reset was cut in its wipe (SyncWipingFile).
	Wiping bool
	Mark   *Incomplete
	// ProjectUser: the session's user is a project user (KindsDiffer).
	// HostKeys: its server's sshd host keys are readable, which a sync
	// across servers sends the push (SyncOptions.Key).
	ProjectUser, HostKeys bool
}

// ParseCurrent reads CurrentExistsScript's output.
func ParseCurrent(out string) Current {
	var c Current
	for _, line := range strings.Split(out, "\n") {
		key, value, _ := strings.Cut(strings.TrimRight(line, "\r"), "\t")
		switch key {
		case "current":
			c.Current = true
		case "incomplete":
			c.Mark = ParseMark(value)
		case "importing":
			c.Importing = true
		case "wiping":
			c.Wiping = true
		case DataCopyFeature:
			c.DataLabels = true
		case "projectuser":
			c.ProjectUser = true
		case "hostkeys":
			c.HostKeys = true
		}
	}
	return c
}

// IncompleteCheck prints "incomplete", a tab and the mark's line when the
// environment's data is partial, "incomplete" alone for a sync's files
// no holder settled, $base set.
const IncompleteCheck = `if [ -e "$base/` + SyncIncompleteFile + `" ]; then printf 'incomplete\t%s\n' "$(cat "$base/` + SyncIncompleteFile + `")"; elif { [ -e "$base/` + SyncStartedFile + `" ] || [ -e "$base/` + SyncTakenFile + `" ]; } && ! ` + LockBusy + `; then echo incomplete; fi`

// ImportRunning succeeds while an --import holds the environment's
// release lock ($base set): the holding file it writes once it holds it,
// with the lock held. Never in a script holding the lock itself:
// LockBusy is always true there.
const ImportRunning = `{ [ -e "$base/` + SyncImportingFile + `" ] && ` + LockBusy + `; }`

// SyncRunning succeeds while a sync's holder holds the child's release
// lock ($base set), its prepare included.
const SyncRunning = `{ [ -e "$base/` + SyncHoldingFile + `" ] && ` + LockBusy + `; }`

// SourceBusy succeeds while a sync from the environment (its push) or an
// export of it holds its sync lock ($base set).
const SourceBusy = `{ [ -e "$base/` + SyncLockFile + `" ] && ! flock -n "$base/` + SyncLockFile + `" true; } 2>/dev/null`

// SnapshotRunning succeeds while a snapshot is taken (its holding file,
// and its lock held), $base set.
const SnapshotRunning = `{ [ -e "$base/` + SnapshotHoldingFile + `" ] && ! flock -n -s "$base/` + SnapshotLockFile + `" true; } 2>/dev/null`

// plainDir is shell, true for a plain devopsy directory ($base set) where an environment with
// releases would be: a checkout or a hand copy with a .devopsy/ and no releases/, which a script
// on an environment refuses as one.
const plainDir = `[ -d "$base/.devopsy" ] && [ ! -d "$base/releases" ]`

// releasesListed is shell listing the environment's releases ($base set), newest first, a
// directory being made (.tmp) left out; newestRelease is its first.
const (
	releasesListed = `ls -1 "$base/releases" 2>/dev/null | grep -v '\.tmp$' | sort -r`
	newestRelease  = releasesListed + ` | head -n 1`
)

// LockBusy succeeds while something holds the environment's release
// lock ($base set): a sync's files are its own then, not leftovers.
const LockBusy = `{ [ -e "$base/.lock" ] && ! flock -n -s "$base/.lock" true; } 2>/dev/null`

// WipingCut succeeds when a reset was cut in its wipe ($base set): its file (SyncWipingFile)
// with nothing holding the release lock, which a reset under way holds. Never in a script
// holding the lock itself, which reads the file alone.
const WipingCut = `{ [ -e "$base/` + SyncWipingFile + `" ] && ! ` + LockBusy + `; }`

// RsyncVanished is rsync's exit code when files vanished between its scan
// and their copy: what a live service does to its own temporary files.
// The copy is complete without them, so both paths say so and go on.
const RsyncVanished = 24

// RsyncVanishedNotice follows "rsync mnt/<entry>: " on both paths.
const RsyncVanishedNotice = "some files vanished during the copy (a running service removed them), the rest is copied"

// ReceiveShim is a sync's receive in the child's container: rsync ($0, with its arguments) as
// a client of the parent's daemon over the container's stdin and stdout, which are the
// session's, so it needs no network and no port. rsync talks to its remote shell's pipes,
// relayed to fds 3 and 4 kept before rsync's stdout goes to stderr for its messages; the
// relay ends when the session's input does (the daemon done), and a background job's stdin
// is /dev/null, hence fd 5. --blocking-io: rsync gives any remote shell but rsh non-blocking
// pipes, and the relay's cat takes the first EAGAIN, once rsync reads slower than the
// session writes, for a failed write.
const ReceiveShim = `exec 3<&0 4>&1 1>&2; exec "$0" --blocking-io -e "sh -c 'exec 5<&0; cat <&5 >&4 & exec cat <&3'" "$@"`

// ReceiveFrom is the parent's daemon as the receive's rsync names it, over its session.
const ReceiveFrom = "devopsy::"

// SyncClaimScript claims the child at base for sync id before a receive's first write, or
// fails: the holder decided already. volume is the receive's named volume (toProject_<key>),
// which must be there before anything is written (the child's prepare, or a reset's wipe,
// makes it), "" for an entry. With wipe (a reset's), the sync's first write wipes the child
// first.
func SyncClaimScript(base, id, volume, toProject, wipe string) string {
	started := Quote(path.Join(base, SyncStartedFile))
	claim := ClaimWriteScript(base, id)
	if wipe != "" {
		open := Quote(path.Join(base, SyncOpenFile(id)))
		return "set -eu\nif mv -f " + open + " " + started + " 2>/dev/null; then\n  ( " + strings.ReplaceAll(strings.TrimSpace(wipe), "\n", "\n  ") + " ) || { devopsy --say error \"wiping the child failed: it holds a partial copy now\"; exit 1; }\nelse\n  " + claim + "fi\n"
	}
	if volume != "" {
		name := Quote(toProject + "_" + volume)
		claim = "docker volume inspect " + name + " >/dev/null 2>&1 || { devopsy --say error \"the child's volume \"" + name + "\" is missing: nothing copied\"; exit 1; }\n" + claim
	}
	return "set -eu\n" + claim
}

// SyncExecScript runs devopsy args in the child's current release (toDir
// is its .devopsy/), as its compose project, with env exported (the sync's
// addresses and arguments, for the child's import): --sync-exec across
// servers.
func SyncExecScript(toDir, toProject string, env map[string]string, args []string) string {
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	exports := ""
	for _, k := range keys {
		exports += "export " + k + "=" + Quote(env[k]) + "\n"
	}
	return "set -eu\ncd " + Quote(path.Dir(toDir)) + "\n" + exports + devopsyCall(toProject, args, true) + "\n"
}

// BuildUtilImageArgs are docker's arguments to build UtilImage from its
// Dockerfile on stdin; refresh pulls its base and caches nothing, for
// the rebuild of an image older than UtilImageMaxAge (with the cache,
// apk's layer would stay as it was).
func BuildUtilImageArgs(refresh bool) []string {
	if refresh {
		return []string{"build", "-q", "--pull", "--no-cache", "-t", UtilImage, "-"}
	}
	return []string{"build", "-q", "-t", UtilImage, "-"}
}
