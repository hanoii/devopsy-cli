package remote

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// VarNameRe is what `--vars` accepts as a variable name.
var VarNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// varsPrelude sets $file to the target's variables file: shared/.env for an
// environment managed with releases (also before its first release), or
// .devopsy/.env for a plain devopsy directory. With a level, that level's
// .env instead (the project's or the instance's), shared by several
// environments.
func varsPrelude(t *Target, level *Level) string {
	s := "set -eu\n" + basePrelude(t)
	if level != nil {
		return s + `base="$root"/` + Quote(level.Dir) + `
file="$base/.env"
plain=
` + eachEnv
	}
	return s + `if [ -d "$base/.devopsy" ] && [ ! -d "$base/releases" ]; then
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
// also gets its other files (inherit, instance, project, parent), for --vars get
// before its first release, and the trace of every variable its current
// release (or plain directory) gets, devopsy's own --env-trace: what
// --vars get gives and the listing counts. A trace that fails is left
// out (the env capability failing): get falls back to the files.
func VarsReadScript(t *Target, level *Level) string {
	s := varsPrelude(t, level) + `printf '%s\n' "$file"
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
	s += `if [ -z "$plain" ] && [ -f "$base/shared/` + ParentEnvFile + `" ]; then emit parent "$base/shared/` + ParentEnvFile + `"; fi
`
	return s + varsTraceDir + `if [ -n "$tdir" ] && vt=$(cd "$tdir" && ` + devopsyCall(t.ComposeName(), []string{envTraceFlag}, false) + ` 2>/dev/null); then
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
	// (inherit, instance, project, nearest first as Levels, then parent,
	// the copy of a parent's server's levels).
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
// takes that level's own lock, which no release takes. stdin is gated (gated_read):
// devopsy sends it once the lock is held. What it sends stays in a shell variable, never
// in a file. After the file's path, one VarsKey line per key says what the edit did to
// it. mode is set or unset.
func varsEdit(mode string) string {
	return gatedRead + `if [ -z "$plain" ]; then
  ` + releaseLock(false, true) + `  mkdir -p "$(dirname "$file")"
fi
umask 077
[ -f "$file" ] || : > "$file"
# What a link points to: the result goes beside it.
t=$(readlink -f "$file")
ve_in=$(gated_read)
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
# Into place in one rename, with the file's mode, so nothing reads it
# empty or cut, whoever owned it (nothing makes one another user's).
chmod "$(stat -c %a "$t" 2>/dev/null || stat -f %Lp "$t")" "$t.tmp"
mv -f "$t.tmp" "$t"
printf '%s\n' "$file"
printf '%s\n' "$ve_keys"
`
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
// (varsEdit's .env, the parent's InheritFile and ParentEnvFile): a cut session leaves
// one, which a release's prelude removes and activation.links never links, shared/ being
// the project's too, where any other .tmp is its own.
var sharedTemporaries = []string{".env.tmp", InheritFile + ".tmp", ParentEnvFile + ".tmp"}

// VarsSetScript sets the KEY=value lines given on stdin, keys their
// names.
func VarsSetScript(t *Target, level *Level, keys []string) string {
	return varsPrelude(t, level) + varsEdit("set") + varsTrace(t, level, keys) + varsApply(t, level)
}

// VarsUnsetScript removes the keys given on stdin, one per line, keys
// their names.
func VarsUnsetScript(t *Target, level *Level, keys []string) string {
	return varsPrelude(t, level) + varsEdit("unset") + varsTrace(t, level, keys) + varsApply(t, level)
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
		call := devopsyCall(t.ComposeName(), args, false)
		return varsTraceDir + `if [ -n "$tdir" ] && vt=$(cd "$tdir" && ` + call + ` 2>/dev/null); then
  printf '` + VarsTrace + `\t%s\n' "$vt"
fi
`
	}
	// An instance's environments are its directories; a project's, its
	// directories or, with instances, theirs: each with its own compose
	// name, from its release.
	call := devopsyCall("", args, false)
	return `vt_one() {
  vt=$(cd "$base/$1/current" && ` + call + ` 2>/dev/null) || return 0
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
	call := func(args ...string) string { return devopsyCall(name, args, false) }
	fn := `# va_apply <base> <dir> [now]: the environment's VarsApplied and its lines; with now,
# its lock taken without waiting, else held by the edit.
va_apply() (
  base=$1
  if [ -n "${3:-}" ]; then
    # Removed meanwhile: no environment to check.
    [ -e "$base/.lock" ] || exit 1
    exec 7<"$base/.lock"
    ` + lockNow(7, "") + ` 2>/dev/null || { printf '` + VarsApplied + `%s\tbusy\n' "$2"; exit 0; }
    ` + staleHolders + `  fi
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
    (cd "$base/current" && ` + call("--prepare-release", "reload") + ` >/dev/null 2>&1) || rm -f "$va_pending"
    va=0
    va_out=$(cd "$base/current" && ` + TargetPendingEnv + `="$va_pending" ` + call(check...) + ` 2>/dev/null </dev/null) || va=$?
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
	return varsPrelude(t, nil) + `if [ -z "$plain" ]; then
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

// InheritWriteScript writes the KEY=value lines on stdin (gated:
// GatedInput, sent once the lock is held) as the target's
// InheritFile, under its release lock, and prints the names among the
// keys given that the child's own shared/.env also sets: those win over
// what was just written. With pendingID, a re-sync's: into that sync's
// SyncInheritPending instead, which it reads and moves into place on go.
func InheritWriteScript(t *Target, keys []string, pendingID string) string {
	return ParentVarsWriteScript(t, keys, pendingID, "", true, false)
}

// ParentVarsSeparator is the line between the sections of
// ParentVarsWriteScript's stdin and of its output: no dotenv line starts
// with "=". Accepted: a line inside a quoted value of the copy, which is
// the parent's text as written, that is exactly this (or starts with
// ParentReadSeparator) would cut its section.
const ParentVarsSeparator = "=devopsy-parent-env="

// ParentVarsWriteScript writes what a child gets from its parent's server
// in one session, under its release lock (gated: GatedInput, sent once
// the lock is held): with inherit, the lines on stdin before
// ParentVarsSeparator as its InheritFile (ParentEnvFile's when copy, the
// whole of stdin otherwise); with copy, the lines after it (all of them
// without inherit) as its ParentEnvFile, removed when empty. With
// inheritPending (a re-sync's id), the inherited variables into that
// sync's SyncInheritPending instead; with copyPending (any sync's: a
// first release's too), the copy into its ParentPendingOf, an empty one
// kept (it removes the child's on go). Everything readable by the deploy user alone. It
// prints, with inherit, the keys given that the child's own shared/.env
// also sets (those win over what was just written), then, with copy,
// ParentVarsSeparator and the keys the child's copy held before (for what
// is new in it).
func ParentVarsWriteScript(t *Target, keys []string, inheritPending, copyPending string, inherit, copy bool) string {
	inheritFile := `"$base/shared/` + InheritFile + `"`
	copyFile := `"$base/shared/` + ParentEnvFile + `"`
	inheritTarget, copyTarget := inheritFile, copyFile
	if inheritPending != "" {
		inheritTarget = `"$base"/` + Quote(SyncInheritPending(inheritPending))
	}
	if copyPending != "" {
		copyTarget = `"$base"/` + Quote(ParentPendingOf(SyncInheritPending(copyPending)))
	}
	s := "set -eu\n" + basePrelude(t) + `if [ -d "$base/.devopsy" ] && [ ! -d "$base/releases" ]; then
  devopsy --say error "$base is a plain directory: nothing of a parent's goes into it"
  exit 1
fi
` + gatedRead + releaseLock(false, true) + `mkdir -p "$base/shared"
# The parent's secrets: never readable by others, on their way either,
# and in memory until they reach their file.
umask 077
pv_in=$(gated_read)
pv_out() { [ -z "$pv_in" ] || printf '%s\n' "$pv_in"; }
`
	switch {
	case inherit && copy:
		s += `: > ` + inheritTarget + `.tmp
: > ` + copyTarget + `.tmp
pv_out | awk -v s=` + Quote(ParentVarsSeparator) + ` -v a=` + inheritTarget + `.tmp -v b=` + copyTarget + `.tmp '$0 == s { f = 1; next } { print > (f ? b : a) }'
`
	case inherit:
		s += `pv_out > ` + inheritTarget + `.tmp
`
	default:
		s += `pv_out > ` + copyTarget + `.tmp
`
	}
	if inherit {
		s += `chmod 600 ` + inheritTarget + `.tmp
mv -f ` + inheritTarget + `.tmp ` + inheritTarget + `
[ ! -f "$base/shared/.env" ] || for k in ` + quoteAll(keys) + `; do
  grep -Eq "^[[:space:]]*(export[[:space:]]+)?$k[[:space:]]*[=:]" "$base/shared/.env" && echo "$k" || true
done
`
	}
	if copy {
		s += `printf '%s\n' ` + Quote(ParentVarsSeparator) + `
[ ! -f ` + copyFile + ` ] || sed -n 's/^[[:space:]]*\(export[[:space:]]\{1,\}\)\{0,1\}\([A-Za-z_][A-Za-z0-9_]*\)[[:space:]]*[=:].*/\2/p' ` + copyFile + `
if [ -s ` + copyTarget + `.tmp ] || [ ` + copyTarget + ` != ` + copyFile + ` ]; then
  chmod 600 ` + copyTarget + `.tmp
  mv -f ` + copyTarget + `.tmp ` + copyTarget + `
else
  rm -f ` + copyTarget + `.tmp ` + copyFile + `
fi
`
	}
	return s
}

// ParseParentVarsWritten reads ParentVarsWriteScript's output: the keys
// the child's own shared/.env shadows, and those its copy held before.
func ParseParentVarsWritten(out string) (shadowed, before []string) {
	a, b, _ := strings.Cut(out, ParentVarsSeparator+"\n")
	return strings.Fields(a), strings.Fields(b)
}

// ParentReadSeparator starts the line before each section
// ParentReadScript prints, followed by its name.
const ParentReadSeparator = "=devopsy-vars= "

// ParentReadScript prints what a child takes from its parent's server,
// each section after a ParentReadSeparator line naming it: with trace,
// "trace", the variables of the parent's current release as its own
// devopsy loads them (--env-trace: what the keys its inherit: names are,
// by level); then, as written, never interpolated, its instance's and
// project's .env and its own parent.env (what it copied from its own
// parent's server, down a chain), those it has: the child's copy
// (ParentEnvFile), read on the child as the child would read those files
// on its own server.
func ParentReadScript(t *Target, trace bool) string {
	// Only a parent with a current release: one destroyed, or a name that
	// reaches another server, fails the read, and the child's copy stays.
	// A file it cannot read fails it too, never an empty section.
	s := "set -eu\n" + basePrelude(t) + `show() {
  printf '%s%s\n' ` + Quote(ParentReadSeparator) + ` "$1"
  if [ -f "$2" ]; then
    cat "$2" || exit 1
    echo
  fi
}
[ -d "$base/current/.devopsy" ] || { devopsy --say error "$base has no current release"; exit 1; }
`
	if trace {
		s += `printf '%s%s\n' ` + Quote(ParentReadSeparator) + ` trace
(cd "$base/current" && ` + devopsyCall(t.ComposeName(), []string{envTraceFlag}, false) + `)
`
	}
	for i := len(t.Levels) - 1; i >= 0; i-- {
		s += "show " + t.Levels[i].Name + ` "$root"/` + Quote(t.Levels[i].Dir+"/.env") + "\n"
	}
	return s + `show parent "$base/shared/` + ParentEnvFile + `"
`
}

// ParentEnvFile is a child's copy of its parent's instance and project
// variables, shared/parent.env, when its parent is on another server:
// those levels are each server's own, so a child elsewhere would not see
// them. Read below the child server's instance and project .env (what its
// own server says wins), linked into each release like inherit.env, and
// rewritten whole from the parent's server by every sync, release,
// reload and --inherit of the child; its first line names where from
// (ParentEnvHeader).
const ParentEnvFile = "parent.env"

// ParentEnvHeader is ParentEnvFile's first line: the address its
// variables come from, which a release, a reload and --inherit copy from
// again (a sync from its own source, and so names it anew). With from
// (a sync --from), that very address; otherwise the child's parent,
// resolved again each time, as the operator names its server then (a
// laptop's alias is not CI's).
func ParentEnvHeader(address string, from bool) string {
	s := "# devopsy: copied from " + address + "'s instance and project .env"
	if from {
		s += " (--from)"
	}
	return s
}

var parentEnvRef = regexp.MustCompile(`^# devopsy: copied from (\S+)'s instance and project \.env( \(--from\))?`)

// ParseParentEnvRef is the address ParentEnvHeader names and whether a
// --from named it; "" without one.
func ParseParentEnvRef(line string) (address string, from bool) {
	if m := parentEnvRef.FindStringSubmatch(line); m != nil {
		return m[1], m[2] != ""
	}
	return "", false
}

// ParentEnvPlain is what ParentEnvReadScript prints for a plain
// directory, or an environment with no current release, which no
// refresh writes into.
const ParentEnvPlain = "plain"

// ParentEnvReadScript prints the first line of t's ParentEnvFile, if it
// has one, or ParentEnvPlain.
func ParentEnvReadScript(t *Target) string {
	return "set -eu\n" + basePrelude(t) + `if [ ! -d "$base/current/.devopsy" ]; then
  echo ` + ParentEnvPlain + `
elif [ -f "$base/shared/` + ParentEnvFile + `" ]; then
  head -n 1 "$base/shared/` + ParentEnvFile + `"
fi
`
}

// ParentEnvCopyScript copies, on one server, the ParentEnvFile of the
// environment at from (its directory under the release root) as t's,
// under t's release lock: what that parent reads from its own parent's
// server, down a chain, under t's own header (sameServerParentEnv).
func ParentEnvCopyScript(t *Target, from, header string, keep bool) string {
	file := `"$base/shared/` + ParentEnvFile + `"`
	// Nothing in a plain directory or an environment never released: a
	// release refuses the one, and a sync of the other copies anew.
	return "set -eu\n" + basePrelude(t) + `[ -d "$base/releases" ] || exit 0
` + releaseLock(false, true) + `mkdir -p "$base/shared"
` + sameServerParentEnv(from, header, keep, file+".tmp") + `if [ -s ` + file + `.tmp ]; then
  mv -f ` + file + `.tmp ` + file + `
else
  rm -f ` + file + `.tmp ` + file + `
fi
`
}

// sameServerParentEnv writes into target what a child on its parent's
// server (from, the parent's directory) gets of its ParentEnvFile: the
// parent's lines under the child's own header, which names the child's
// source (never the parent's: a --from of the parent's is not the
// child's); without any, the header alone when keep (a --from, which the
// child's later copies follow), else nothing (an empty file: none).
func sameServerParentEnv(from, header string, keep bool, target string) string {
	src := `"$root"/` + Quote(from+"/shared/"+ParentEnvFile)
	alone := `: > ` + target
	if keep {
		alone = `printf '%s\n' ` + Quote(header) + ` > ` + target
	}
	return `(umask 077
if [ -f ` + src + ` ]; then
  { printf '%s\n' ` + Quote(header) + `; sed '1{/^# devopsy: copied from /d;}' ` + src + `; } > ` + target + `
else
  ` + alone + `
fi)
`
}

// ParentEnvWriteScript writes the lines on stdin as t's ParentEnvFile
// alone (ParentVarsWriteScript with copy).
func ParentEnvWriteScript(t *Target, pendingID string) string {
	return ParentVarsWriteScript(t, nil, "", pendingID, false, true)
}
