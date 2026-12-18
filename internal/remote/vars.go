package remote

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/hanoii/devopsy-cli/internal/activity"
)

// VarNameRe is what `--vars` accepts as a variable name.
var VarNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// varsPrelude sets $file to the target's variables file: shared/.env for an
// environment managed with releases (also before its first release), or
// .devopsy/.env for a plain devopsy directory. With a level, that level's
// .env instead (the project's or the instance's), shared by several
// environments.
func varsPrelude(t *Target, level *Level, asked string) string {
	s := "set -eu\n" + basePrelude(t, asked)
	if level != nil {
		// A level's base names no environment and holds no operation's record: no sweep runs there
		// (act_level, ActivitySweep).
		return s + `base="$root"/` + Quote(level.Dir) + ` act_level=1
file="$base/.env"
plain=
` + eachEnv
	}
	return s + `if ` + plainDir + `; then
  file="$base/.devopsy/.env"
  plain=1
else
  file="$base/shared/.env"
  plain=
fi
`
}

// eachEnv defines each_env <command>...: runs it with each environment under the level at
// $base that has a current release, its directory under $base, with or without
// instances: a directory with releases/ beside its current link, never what a cut
// removal left (removeBase's .rm.) nor a directory inside an environment (its shared/,
// the project's, holding a current/).
const eachEnv = `each_env() {
  for ee_d in "$base"/*/current "$base"/*/*/current; do
    { [ -L "$ee_d" ] && [ -d "$ee_d/.devopsy" ]; } || continue
    ee_e=${ee_d%/current}
    [ -d "$ee_e/releases" ] || continue
    ee_e=${ee_e#"$base"/}
    case "$ee_e" in *.rm.*) continue ;; esac
    "$@" "$ee_e"
  done
}
`

// VarsReadScript prints the variables file's path, then sections (see
// ReadVarsOutput): the file's content, if any, and the configs of the
// releases that read it, for their secrets: (every environment's current
// one under a project's or an instance's directory). An environment's
// also gets its other files (inherit, instance, project), for --vars get
// before its first release, and the trace of every variable its current
// release (or plain directory) gets, devopsy's own --env-trace: what
// --vars get gives and the listing counts. A trace that fails is left
// out (the env capability failing): get falls back to the files. Its read is a line of the
// activity log, written before anything of it is sent (readLine, optional): on the file's
// environment or level, shown where the operator will print a value unmasked (get, list
// --show), its claim.
func VarsReadScript(t *Target, level *Level, shown bool) string {
	s := varsPrelude(t, level, "--vars") + readLine(activity.ReadVars, varsEnv(t, level), "", shown) + `printf '%s\n' "$file"
emit() { printf '%s %s\n' "$1" "$(wc -c < "$2" | tr -d ' ')"; cat "$2"; }
if [ -f "$file" ]; then emit env "$file"; fi
`
	if level != nil {
		return s + `vr_configs() {
  for c in "$base/$1"/current/.devopsy/config*.yaml; do
    if [ -f "$c" ]; then emit config "$c"; fi
  done
}
each_env vr_configs
`
	}
	s += `for c in "$base"/current/.devopsy/config*.yaml "$base"/.devopsy/config*.yaml; do
  if [ -f "$c" ]; then emit config "$c"; fi
done
`
	s += `if [ -z "$plain" ] && [ -f "$base/shared/` + InheritFile + `" ]; then emit ` + LevelInherit + ` "$base/shared/` + InheritFile + `"; fi
`
	for _, l := range t.Levels {
		s += `if [ -z "$plain" ] && [ -f "$root"/` + Quote(l.Dir+"/.env") + ` ]; then emit ` + Quote(l.Name) + ` "$root"/` + Quote(l.Dir+"/.env") + `; fi
`
	}
	return s + varsTraceDir + `if [ -n "$tdir" ] && vt=$(cd "$tdir" && ` + mutedDevopsyCall(t.ComposeName(), []string{envTraceFlag}) + `); then
  printf 'trace %s\n' "$(printf '%s' "$vt" | wc -c | tr -d ' ')"
  printf '%s' "$vt"
fi
`
}

// LevelInherit names a child's inherited variables in VarsReadScript's
// sections, as cli.LevelInherit names their definitions.
const LevelInherit = "inherit"

// envTraceFlag is cli.EnvTraceFlag (remote cannot import cli).
const envTraceFlag = "--env-trace"

// varsTraceDir sets $tdir to where devopsy reads the environment's
// variables as its commands get them: a plain directory, else the
// current release; empty before a first release.
const varsTraceDir = `if [ -n "$plain" ]; then
  tdir=$base
elif [ -d "$base/current/.devopsy" ]; then
  tdir=$base/current
else
  tdir=
fi
`

// VarsOutput is what VarsReadScript printed.
type VarsOutput struct {
	File    string
	Content string
	// Configs are the contents of the configs found.
	Configs []string
	// Files are the environment's other variables files, by level
	// (inherit, instance, project, nearest first as Levels).
	Files map[string]string
	// Trace is devopsy's --env-trace there, empty without one.
	Trace string
}

// ReadVarsOutput parses VarsReadScript's output: the file's path on a
// line, then sections, each a "<kind> <bytes>" line and that many bytes.
func ReadVarsOutput(out string) (VarsOutput, error) {
	var v VarsOutput
	v.File, out, _ = strings.Cut(out, "\n")
	for out != "" {
		header, rest, _ := strings.Cut(out, "\n")
		kind, size, _ := strings.Cut(header, " ")
		n, err := strconv.Atoi(size)
		if err != nil || n < 0 || n > len(rest) {
			return v, fmt.Errorf("unexpected output from the server: %q", header)
		}
		switch kind {
		case "env":
			v.Content = rest[:n]
		case "config":
			v.Configs = append(v.Configs, rest[:n])
		case "trace":
			v.Trace = rest[:n]
		default:
			if v.Files == nil {
				v.Files = map[string]string{}
			}
			v.Files[kind] = rest[:n]
		}
		out = rest[n:]
	}
	return v, nil
}

// varsEdit rewrites $file with awk. For set, stdin has the new KEY=value
// lines: an existing key's first line is replaced in place, later duplicates
// dropped, and new keys appended, in order. For unset, stdin has the keys,
// one per line, and their lines are dropped. A quoted value over several
// lines (compose's parser reads them) is its key's, all of it. Comments, blank lines and
// everything else stay as they are. An environment's edit takes its release lock, so it
// never interleaves with a deploy writing its own secrets; an instance's or a project's
// takes that level's own lock, which no release takes, and a plain directory's a lock on its
// .devopsy/ itself (varsLock). stdin is gated (gated_read):
// devopsy sends it once the lock is held. What it sends stays in a shell variable, never
// in a file. After the file's path, one VarsKey line per key says what the edit did to
// it. mode is set or unset. Its activity is one line (oneLineEdit, armed before the lock, past
// the prelude's refusals, which write none: a wait given up is its note, then the line busy), on the edited file's environment
// or level (varsEnv), right after the mv: the names it changed (added or changed, removed), and
// those it left as they were (same, absent), never a value; at its exit before then, cancelled
// for a session gone in the gated read, else by its exit.
func varsEdit(t *Target, level *Level, mode string) string {
	kind := activity.KindVarsSet
	if mode == "unset" {
		kind = activity.KindVarsUnset
	}
	return NoExit255 + activityHelpers(kind, varsEnv(t, level)) + oneLineEdit("") + gatedRead + varsLock(level) + `umask 077
[ -f "$file" ] || : > "$file"
# What a link points to: the result goes beside it.
t=$(readlink -f "$file")
# gated_read runs in a subshell: its session gone sets no result there.
ve_in=$(gated_read) || { act_result ` + activity.ResultCancelled + `; exit 1; }
# awk's stdout is the new file, its stderr each key's outcome (names only).
ve_keys=$(printf '%s\n' "$ve_in" | awk -v mode=` + mode + ` -v sq="'" '
  # closes: s has quote q unescaped, which ends a quoted value.
  function closes(s, q) { gsub(/\\\\/, "", s); gsub("\\\\" q, "", s); return index(s, q) > 0 }
  # blank: line l gives its key an empty value, however written (A=, A='', A="").
  function blank(l) { sub(/^[^=:]*[=:][ \t]*/, "", l); sub(/[ \t\r]*$/, "", l); return l == "" || l == "\"\"" || l == sq sq }
  NR == FNR {
    k = $0; sub(/=.*/, "", k)
    if ((k in line) || (k in drop)) next
    order[++n] = k
    if (mode == "set") line[k] = $0; else drop[k] = 1
    next
  }
  # A quoted value goes on until its quote closes: those lines belong to
  # its key, and none is a key itself.
  q != "" {
    if (!skip) print
    if (closes($0, q)) q = ""
    next
  }
  {
    # KEY=value, or KEY: value, which the compose parser reads alike.
    k = $0; sub(/^[ \t]*(export[ \t]+)?/, "", k); sub(/[ \t]*[=:].*/, "", k)
    skip = 0
    if ($0 ~ /[=:]/ && (k in drop)) { skip = 1; seen[k] = 1 }
    else if ($0 ~ /[=:]/ && (k in line)) {
      # A second line of it, or one of several lines, changes the file.
      if (!(k in done)) print line[k]; else several[k] = 1
      done[k] = 1; old[k] = $0
      skip = 1
    } else print
    v = $0; sub(/^[^=:]*[=:][ \t]*/, "", v); c = substr(v, 1, 1)
    if ($0 ~ /[=:]/ && (c == "\"" || c == sq) && !closes(substr(v, 2), c)) {
      q = c
      if (skip && (k in line)) several[k] = 1
    }
  }
  END {
    for (i = 1; i <= n; i++) {
      k = order[i]
      if (mode == "unset") o = (k in seen) ? "removed" : "absent"
      else if (!(k in done)) { print line[k]; o = "added" }
      else if (!(k in several) && (old[k] == line[k] || (blank(old[k]) && blank(line[k])))) o = "same"
      else o = "changed"
      printf "` + VarsKey + `%s\t%s\n", o, k > "/dev/stderr"
    }
  }
' - "$file" 2>&1 > "$t.tmp") || { rm -f "$t.tmp"; printf '%s\n' "$ve_keys" >&2; exit 1; }
# The names for the activity's line, by their outcome: changed (added, changed, removed), or
# left as they were (same, absent).
ve_changed=$(printf '%s\n' "$ve_keys" | awk -F '\t' '$2 == "added" || $2 == "changed" || $2 == "removed" { printf "%s ", $3 }')
ve_same=$(printf '%s\n' "$ve_keys" | awk -F '\t' '$2 == "same" || $2 == "absent" { printf "%s ", $3 }')
# Into place in one rename, with the file's mode, so nothing reads it
# empty or cut, whoever owned it (nothing makes one another user's).
chmod "$(stat -c %a "$t" 2>/dev/null || stat -f %Lp "$t")" "$t.tmp"
mv -f "$t.tmp" "$t"
ol_changed=$ve_changed ol_same=$ve_same
ol_written
printf '%s\n' "$file"
printf '%s\n' "$ve_keys"
`
}

// varsLock is a --vars edit's lock: an environment's release lock, $file in its shared/ made
// then; a level's own lock in its directory, named by its file, which only its edits take; a
// plain directory's on its .devopsy/ itself (lockDir), which leaves no file in the checkout for
// its next release to carry (lockOn): two edits at once would share $t.tmp and lose one.
func varsLock(level *Level) string {
	if level != nil {
		return lockOn(lockFile, `"$base/.lock"`, `mkdir -p "$base"`, "another edit of $file", false, false)
	}
	return `if [ -z "$plain" ]; then
  ` + releaseLock(false, true) + `  mkdir -p "$(dirname "$file")"
else
` + indent(lockOn(lockDir, `"$base/.devopsy"`, `[ -d "$base/.devopsy" ] || { devopsy --say error "$base/.devopsy is gone"; exit 1; }`, "another edit of $file", false, false), "  ") + `fi
`
}

// readLine is a script's read of an environment's values (what, activity.ReadVars or
// ReadInherit) as a line of the activity log, on env, naming child for a parent's read: optional
// (act_try), so a read is never refused for the log, and nothing on a server whose writer lacks
// the kind.
func readLine(what, env, child string, shown bool) string {
	s := "act_try " + ActivityAccessFeature + " line " + activity.KindRead + " --pid $$ --what " + what + " --env " + Quote(env)
	if child != "" {
		s += " --child " + Quote(child)
	}
	if shown {
		s += " --shown"
	}
	return s + "\n"
}

// varsEnv is the env of a --vars script's activity: the level's directory form (<project>/,
// <project>/<instance>/), else the environment's (a plain directory's as any).
func varsEnv(t *Target, level *Level) string {
	if level != nil {
		return level.Dir + "/"
	}
	return t.Path
}

// VarsKey starts each line a --vars set or unset prints after the file's path: then a
// key's outcome, a tab and the key (ParseVarsKeys). An unset's is removed or absent
// (no line of it there), a set's added, changed or same (its one line there already
// the line sent, or both giving it an empty value).
const VarsKey = "key\t"

// ParseVarsKeys reads the VarsKey lines of what a --vars set or unset printed: each
// key's outcome.
func ParseVarsKeys(out string) map[string]string {
	keys := map[string]string{}
	for _, l := range strings.Split(out, "\n") {
		if rest, ok := strings.CutPrefix(l, VarsKey); ok {
			o, k, _ := strings.Cut(rest, "\t")
			keys[k] = o
		}
	}
	return keys
}

// sharedTemporaries are the files devopsy writes in shared/ on their way into place
// (varsEdit's .env, the parent's InheritFile): a cut session leaves one, which a release's
// prelude removes and activation.links never links, shared/ being the project's too, where
// any other .tmp is its own.
var sharedTemporaries = []string{".env.tmp", InheritFile + ".tmp"}

// VarsSetScript sets the KEY=value lines given on stdin, keys their
// names.
func VarsSetScript(t *Target, level *Level, keys []string) string {
	return varsPrelude(t, level, activity.KindVarsSet) + varsEdit(t, level, "set") + varsTrace(t, level, keys) + varsApply(t, level)
}

// VarsUnsetScript removes the keys given on stdin, one per line, keys
// their names.
func VarsUnsetScript(t *Target, level *Level, keys []string) string {
	return varsPrelude(t, level, activity.KindVarsUnset) + varsEdit(t, level, "unset") + varsTrace(t, level, keys) + varsApply(t, level)
}

// VarsTrace starts the lines a --vars set or unset prints after the
// file's path, one per environment its file reaches that has a current
// release (the environment itself; every one under an instance's or a
// project's directory): its directory under the edited level's ("" for
// the environment's own), a tab, and the keys' --env-trace there, with
// the change made (ParseVarsTraces). What --vars says: the value a set
// overrides, the files that override what it set, what an unset leaves.
// A trace that fails is left out: they are hints.
const VarsTrace = "trace\t"

func varsTrace(t *Target, level *Level, keys []string) string {
	args := append([]string{envTraceFlag}, keys...)
	if level == nil {
		// As VarsReadScript's, with the target's compose name.
		call := mutedDevopsyCall(t.ComposeName(), args)
		return varsTraceDir + `if [ -n "$tdir" ] && vt=$(cd "$tdir" && ` + call + `); then
  printf '` + VarsTrace + `\t%s\n' "$vt"
fi
`
	}
	// An instance's environments are its directories; a project's, its
	// directories or, with instances, theirs: each with its own compose
	// name, from its release.
	call := mutedDevopsyCall("", args)
	return `vt_one() {
  vt=$(cd "$base/$1/current" && ` + call + `) || return 0
  printf '` + VarsTrace + `%s\t%s\n' "$1" "$vt"
}
each_env vt_one
`
}

// VarsApplied starts the line a --vars set or unset prints after the file's path for
// each environment it checked, then a tab, the environment's directory under the edited
// level's ("" for the environment's own edit), a tab and its word: plain for a plain
// directory, first with nothing released yet, marked when its data is from a sync, an
// import or a restore that did not complete (a reload and a release refuse there), cut
// when its release was cut off past its switch (the lock is held: no activation runs),
// busy when something held its lock (an instance's or a project's edit never waits for
// one), else its --check-images --hint exit (0: a reload applies the change, CheckImagesReleaseExit: only a
// release, CheckImagesMissingExit: compose requires a variable not set). Its check's lines follow, each after
// VarsAppliedLine and the directory (ParseVarsApplied). The check reads the imports
// again as a reload does (--prepare-release reload, its pending file removed after; with
// a source down, the release's). Under the release lock, nothing changed by it.
const VarsApplied = "apply\t"

// VarsAppliedLine starts each line of an environment's check after its VarsApplied.
const VarsAppliedLine = "applied\t"

// varsApply checks what the edit does: in the environment, or with a level in each of
// its environments that has a current release (each_env), each under its own release lock
// taken without waiting (the edit holds the level's). The check's stdin is nothing: the
// session's is the operator's values, and it runs the project's code.
func varsApply(t *Target, level *Level) string {
	check := []string{"--check-images", "--hint"}
	// The environment's own edit runs under its compose name, as every command of it; a
	// level's environments each read theirs from their release (devopsy-target.env).
	name := t.ComposeName()
	if level != nil {
		name = ""
	}
	call := func(args ...string) string { return mutedDevopsyCall(name, args) }
	fn := `# va_apply <base> <dir> [now]: the environment's VarsApplied and its lines; with now,
# its lock taken without waiting, else held by the edit.
va_apply() (
  base=$1 act_level=
  if [ -n "${3:-}" ]; then
    # Removed meanwhile: no environment to check.
    [ -e "$base/.lock" ] || exit 1
    exec 7<"$base/.lock"
    ` + lockNow(7, "") + ` 2>/dev/null || { printf '` + VarsApplied + `%s\tbusy\n' "$2"; exit 0; }
` + indent(heldAlone, "    ") + `  fi
  if [ ! -L "$base/current" ] || [ ! -d "$base/current/.devopsy" ]; then
    printf '` + VarsApplied + `%s\tfirst\n' "$2"
  elif [ -e "$base/` + SyncIncompleteFile + `" ] || [ -e "$base/` + SyncStartedFile + `" ] || [ -e "$base/` + SyncTakenFile + `" ]; then
    printf '` + VarsApplied + `%s\tmarked\n' "$2"
  elif [ -f "$base/` + ActivatingFile + `" ]; then
    printf '` + VarsApplied + `%s\tcut\n' "$2"
  else
    # Never a reason for the edit to fail: what it says is a hint.
    va_rel=$(readlink "$base/current") || va_rel=
    va_rel="$base/${va_rel%/` + CodeDir + `}"
    va_pending="$va_rel/` + TargetReloadFile + `"
    rm -f "$va_pending"
    (cd "$base/current" && ` + call("--prepare-release", "reload") + ` >/dev/null) || rm -f "$va_pending"
    va=0
    va_out=$(cd "$base/current" && ` + TargetPendingEnv + `="$va_pending" ` + call(check...) + ` </dev/null) || va=$?
    rm -f "$va_pending"
    printf '` + VarsApplied + `%s\t%s\n' "$2" "$va"
    printf '%s\n' "$va_out" | while IFS= read -r va_l; do
      [ -z "$va_l" ] || printf '` + VarsAppliedLine + `%s\t%s\n' "$2" "$va_l"
    done
  fi
)
`
	if level == nil {
		return fn + `if [ -n "$plain" ]; then
  printf '` + VarsApplied + `\tplain\n'
else
  va_apply "$base" "" || true
fi
`
	}
	return fn + timerStart("va_t") + `va_n=0
va_one() { if va_apply "$base/$1" "$1" now; then va_n=$((va_n + 1)); fi; }
each_env va_one
if [ "$va_n" -gt 0 ]; then
  ` + sayTook("va_t", `"checked the change in each environment"`) + `fi
`
}

// VarsHintScript is the follow-up alone, for what changed t's variables
// another way (--inherit): an empty line where --vars prints its file's
// path, then varsApply's, under the release lock.
func VarsHintScript(t *Target) string {
	return varsPrelude(t, nil, activity.KindInherit) + `if [ -z "$plain" ]; then
  ` + releaseLock(false, false) + `fi
printf '\n'
` + varsApply(t, nil)
}

// Applied is what varsApply found in one environment: its directory under the edited
// level's ("" for the environment's own edit), its word (VarsApplied), its check's lines.
type Applied struct {
	Dir, Word string
	Lines     []string
}

// ParseVarsApplied reads what a --vars set or unset printed: the file's path, then each
// environment's Applied, in order (its traces are ParseVarsTraces').
func ParseVarsApplied(out string) (file string, applied []Applied) {
	file, rest, _ := strings.Cut(strings.TrimRight(out, "\n"), "\n")
	for _, l := range strings.Split(rest, "\n") {
		if head, ok := strings.CutPrefix(l, VarsApplied); ok {
			dir, word, _ := strings.Cut(head, "\t")
			applied = append(applied, Applied{Dir: dir, Word: word})
		} else if line, ok := strings.CutPrefix(l, VarsAppliedLine); ok && len(applied) > 0 {
			dir, text, _ := strings.Cut(line, "\t")
			if last := &applied[len(applied)-1]; last.Dir == dir {
				last.Lines = append(last.Lines, text)
			}
		}
	}
	return file, applied
}

// ParseVarsTraces reads the VarsTrace lines of what a --vars set or
// unset printed: each environment's directory ("" for the edited
// environment's own) and its trace.
func ParseVarsTraces(out string) map[string]string {
	traces := map[string]string{}
	for _, l := range strings.Split(out, "\n") {
		if rest, ok := strings.CutPrefix(l, VarsTrace); ok {
			dir, trace, _ := strings.Cut(rest, "\t")
			traces[dir] = trace
		}
	}
	return traces
}

// InheritFile is a child's inherited variables, shared/inherit.env on its
// server (linked into each release like every shared entry), written
// whole by every inherit, below the child's own shared/.env and above its
// server's instance and project files.
const InheritFile = "inherit.env"

// InheritWriteScript writes of the KEY=value lines on stdin (gated: GatedInput, sent once the
// lock is held), one a key, those the child takes from its parent as its target's InheritFile,
// under its release lock, readable by the deploy user alone: takes, a release's (its
// checkout's config, Inherits), else, nil, what its current release takes (--release-inherit
// takes, the server's own devopsy), refused without one or when that read fails. It prints a takes line for each key the
// child takes, and a shadowed line for each written that the child's own shared/.env also
// sets, which wins over it. With pendingID, a re-sync's: into that sync's SyncInheritPending
// instead, which it reads and moves into place on go. An --inherit's (takes nil, no pendingID)
// writes its one activity line right after its file's mv, ok, from parent (its resolved address),
// naming the keys written, else at its exit by its result; a sync's and a first release's write
// is theirs and writes none. asked is the job's kind (basePrelude): an --inherit's, a sync's,
// a reset's or a release's.
func InheritWriteScript(t *Target, takes []string, pendingID, parent, asked string) string {
	target := `"$base/shared/` + InheritFile + `"`
	if pendingID != "" {
		target = `"$base"/` + Quote(SyncInheritPending(pendingID))
	}
	// A first release's write may make $base, after what every release needs of the server, as
	// its upload does (serverReady); any other has it and never makes it.
	first := takes != nil && pendingID == ""
	ready, current, names := "", "", `iw_takes=`+Quote(strings.Join(takes, " "))+"\n"
	if first {
		ready = serverReady(t, ServerReadyRefuseWord)
	}
	// An --inherit's activity: its line once its file is in place, ok, naming the keys written,
	// read from the file once in place (oneLineEdit): whatever ends the
	// script after (the takes lines on a session gone) changes nothing of what it wrote.
	act, refused, read := "", "", "iw_in=$(gated_read)\n"
	changed, written := "", ""
	if takes == nil && pendingID == "" {
		act = NoExit255 + activityHelpers(activity.KindInherit, t.Path) + oneLineEdit(" --parent "+Quote(parent))
		refused = "act_result " + activity.ResultRefused + "; "
		// gated_read runs in a subshell: its session gone sets no result there.
		read = "iw_in=$(gated_read) || { act_result " + activity.ResultCancelled + "; exit 1; }\n"
		// The names read from the file before its mv, as varsEdit's are, and set only once it
		// went through: an mv that fails names no key.
		changed = "iw_changed=$(sed -n 's/^\\([A-Za-z_][A-Za-z0-9_]*\\)=.*/\\1/p' " + target + ".tmp | tr '\\n' ' ')\n"
		written = "ol_changed=$iw_changed\nol_written\n"
	}
	if takes == nil {
		// Checked before the lock, which then never makes $base, and again once it is held, as
		// the holder does; read before anything is written, so a read that fails ends the script
		// with the file as it was.
		current = `[ -d "$base/current/.devopsy" ] || { ` + refused + noCurrentSays(t) + `; exit 1; }
`
		names = current + releaseInherit("iw_takes", InheritTakesWord)
	}
	return "set -eu\n" + basePrelude(t, asked) + act + ready + `if ` + plainDir + `; then
  ` + refused + `devopsy --say error "$base is a plain directory: nothing of a parent's goes into it"
  exit 1
fi
` + current + gatedRead + releaseLock(false, first) + names + `mkdir -p "$base/shared"
# The parent's secrets: never readable by others, on their way either,
# and in memory until they reach their file.
umask 077
` + read + `{ [ -z "$iw_in" ] || printf '%s\n' "$iw_in"; } | awk -v t=" $iw_takes " '{ k = substr($0, 1, index($0, "=") - 1) } k != "" && index(t, " " k " ") > 0' > ` + target + `.tmp
chmod 600 ` + target + `.tmp
` + changed + `mv -f ` + target + `.tmp ` + target + `
` + written + envSets + `for k in $iw_takes; do
  printf 'takes\t%s\n' "$k"
  ! sed -n 's/^\([A-Za-z_][A-Za-z0-9_]*\)=.*/\1/p' ` + target + ` | grep -qx "$k" || ! env_sets "$k" "$base/shared/.env" || printf 'shadowed\t%s\n' "$k"
done
`
}

// ParseInheritWritten reads InheritWriteScript's output: the keys the child takes, and those
// written that its own shared/.env shadows. A name alone: the child's server answers.
func ParseInheritWritten(out string) (takes, shadowed []string) {
	for _, line := range strings.Split(out, "\n") {
		key, k, _ := strings.Cut(strings.TrimRight(line, "\r"), "\t")
		if !VarNameRe.MatchString(k) {
			continue
		}
		switch key {
		case "takes":
			takes = append(takes, k)
		case "shadowed":
			shadowed = append(shadowed, k)
		}
	}
	return takes, shadowed
}

// ParentReadScript prints the variables of the parent's current release
// as its own devopsy loads them (--env-trace: what the keys its inherit:
// names are, by level), for what a child takes from its parent's server, child its
// address as the operator named it: the read is a line of the parent's activity log, written
// before the trace (readLine, optional), naming the child. asked is the job's kind
// (basePrelude): its trace may wait for the claims' lock.
func ParentReadScript(t *Target, child, asked string) string {
	// Only a parent with a current release: one destroyed, or a name that
	// reaches another server, fails the read.
	return "set -eu\n" + basePrelude(t, asked) + `[ -d "$base/current/.devopsy" ] || { devopsy --say error "$base has no current release"; exit 1; }
` + readLine(activity.ReadInherit, t.Path, child, false) + `cd "$base/current" && ` + devopsyCall(t.ComposeName(), []string{envTraceFlag}, false) + `
`
}
