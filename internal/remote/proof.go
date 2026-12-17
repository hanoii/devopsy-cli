package remote

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// A session's proof (report.ProofReader): every session but a -t one starts by making a token
// on the server, saying it on stderr, and handing it to the devopsy calls of its script alone,
// which frame their own lines with it, so the operator tells the server's devopsy's lines from
// a build's, a step's or a container's that say the same words.

// ProofEnv is the variable a session's token reaches a devopsy call through (report.ProofEnv): set
// for that call alone (the head's devopsy function, devopsyCall), never exported, so no tool the
// script runs gets it, and taken out of its environment by the server's devopsy before anything
// else.
const ProofEnv = report.ProofEnv

// ProvenLinesFeature is the server's devopsy taking its session's token: an older one would leave
// the variable to what it runs (compose, a project's command), so every session that sends one
// needs it (Call.Run).
const ProvenLinesFeature = "proven-lines"

// ProofVar is the head's shell variable holding the session's token, never exported: the head
// unsets it first, so a session whose environment already has it (sshd's SetEnv, pam_env) keeps
// its export off the token.
const ProofVar = "dv_proof"

// proofHead starts every session's script, ahead of anything a project runs: its token, 16
// random bytes as 32 hex digits made on the server, said once on stderr (report.ProofAnnounce),
// and a devopsy function handing it to each devopsy the script calls by name; a server that
// makes no token says so and runs nothing. A -t session's is the same with no token: its
// terminal is its command's own, and nothing there is proven. The token is never in the
// script's text nor in a command's arguments, which every user of the host may read
// (/proc/<pid>/cmdline).
func proofHead(tty bool) string {
	token := ProofVar + `=$(od -An -N16 -tx1 /dev/urandom 2>/dev/null | tr -d ' \n')
` + tokenKept("; "+echoLine(report.ErrorLevel, "this server made no token for the session from /dev/urandom: nothing ran")+"; exit 1") + `printf '` + report.ProofAnnounce + `%s\n' "$` + ProofVar + `" >&2
`
	if tty {
		token = ProofVar + "=\n"
	} else {
		token += frameFunction
	}
	// Its variable unset first: a shell keeps the export of a name its environment had across an
	// assignment.
	return "unset " + ProofVar + "\n" + token + headDevopsy
}

// headDevopsy is the head's devopsy function, the one text proofHead, ProofTaken and ProofRead
// define it by: each devopsy a script calls by name gets the session's token and the nested
// marker (NestedEnv) for that call alone, so devopsy's own calls write no line of what they
// exec or read (devopsyCommand marks the calls that pass the function by). With it, act_try
// <feature> <writer's words>...: an optional line of the activity log, the writer run where
// the server lists the feature and nothing run where it does not, its output and failure
// dropped, closing what a script holds (the record's fd 4, its locks' fds 5 to 9, its stdin, but
// for --key-line, whose lines come on it), bounded (actTryBound, SIGKILL, the writer ignoring the
// others) where coreutils' timeout is there: a writer that hangs never keeps a way in closed
// (the group's stderr /dev/null too: a shell says a job it waited for was killed). The features
// are $server_features, basePrelude's, else read once by act_try itself (act_features: the
// --ssh-keys scripts have no prelude), the same way and bounded alike, any failure (no devopsy
// there) taken for none. It carries no token, since it says nothing, and its own devopsy
// --activity-write is no script's need, the head being put in front once the needs were read
// (Call.Run).
//
// act_gave_up <lock> [<held>] is the one note of a script's lock wait that gave up
// (lock-gave-up, through act_try): the lock by its name (activity.Locks), the wait's words for
// what held it, what asked (act_kind, the operation's, else act_asked, a script's without one)
// and the environment (act_env, basePrelude's, an operation's own where its helpers set it).
// Every give-up branch calls it before it says anything, and only for flock's own timeout, never
// a wait a signal ended (lockWaitOr, image_lock, keysLock).
const headDevopsy = `devopsy() { ` + NestedEnv + `=1 ` + ProofEnv + `=$` + ProofVar + ` command devopsy "$@"; }
act_try() {
  [ -n "${server_features+x}" ] || server_features=" $(act_features) " || server_features=
  case " $server_features " in *" $1 "*) ;; *) return 0 ;; esac
  shift
  case " $* " in
    *" --key-line "*) act_write "$@" ;;
    *) act_write "$@" </dev/null ;;
  esac
}
act_write() {
  if command -v timeout >/dev/null 2>&1; then
    { timeout -s KILL ` + actTryBound + ` devopsy ` + ActivityWriteFlag + ` "$@" 4>&- 5>&- 6>&- 7>&- 8>&- 9>&- >/dev/null; } 2>/dev/null || true
  else
    command devopsy ` + ActivityWriteFlag + ` "$@" 4>&- 5>&- 6>&- 7>&- 8>&- 9>&- >/dev/null 2>&1 || true
  fi
}
act_gave_up() {
  act_ask=${act_kind:-${act_asked:-}}
  act_try ` + ActivityAccessFeature + ` note ` + activity.KindLockGaveUp + ` --lock "$1" ${2:+--held "$2"} ${act_ask:+--asked "$act_ask"} ${act_env:+--env "$act_env"} --pid "$$"
}
act_features() {
  if command -v timeout >/dev/null 2>&1; then
    { timeout -s KILL ` + actTryBound + ` devopsy --release-settings 4>&- 5>&- 6>&- 7>&- 8>&- 9>&- </dev/null; } 2>/dev/null
  else
    command devopsy --release-settings 4>&- 5>&- 6>&- 7>&- 8>&- 9>&- </dev/null 2>/dev/null
  fi | ` + featuresOf + `
}
`

// featuresOf prints the features= line's value of --release-settings' output on its stdin: how
// basePrelude's check and act_try read what a server's devopsy has.
const featuresOf = `sed -n 's/^features=//p'`

// actTryBound is act_try's bound on its writer, in seconds.
const actTryBound = "3"

// ProofTaken starts a script a devopsy runs itself with a token it made (a sync child's request,
// a root run), in the script's environment as ProofEnv: taken into the head's variable and out of
// the environment before anything runs, only as 32 hex digits, with the head's dv_frames and
// devopsy function, so the script's lines and devopsy calls prove as a session's do, and nothing
// it runs inherits the token.
func ProofTaken() string {
	return "unset " + ProofVar + "\n" + ProofVar + "=${" + ProofEnv + ":-}\nunset " + ProofEnv + "\n" + proofKept()
}

// ProofRead starts a root run's script (a hostRun), its token the first line of its stdin, which
// the devopsy that starts it writes there: never in Docker's arguments, its environment or the
// container's, which another reader of the daemon sees. Taken as ProofTaken takes it.
func ProofRead() string {
	return "unset " + ProofVar + "\nIFS= read -r " + ProofVar + " || " + ProofVar + "=\n" + proofKept()
}

// proofKept is the end of ProofTaken and ProofRead: the token in the head's variable kept only
// as 32 hex digits, with the head's dv_frames and devopsy function (headDevopsy).
func proofKept() string {
	return tokenKept("") + frameFunction + headDevopsy
}

// tokenKept is the one check of a token a script holds: the head's variable kept only as 32 hex
// digits, else emptied, then orElse run (a refusal, or nothing).
func tokenKept(orElse string) string {
	return "case $" + ProofVar + " in *[!0-9a-f]*) " + ProofVar + "= ;; esac\n[ ${#" + ProofVar + "} = 32 ] || { " + ProofVar + "=" + orElse + "; }\n"
}

// ProofAssign is proofAssign for a script devopsy builds outside this package (a root run's exec
// of devopsy, rootReadOther): the head's token for that one command.
const ProofAssign = proofAssign

// frameFunction is the head's dv_frames, framedLines' writer where the script holds a token: its
// arguments after the first, lines, framed as report.Frames frames them, escaped the same (a
// control character, a bidi control and a byte that is no UTF-8, as report.Copyable shows
// them), the same kinds and the same parts cut at the same bytes (report.FrameRoom), each write
// within report.FrameWrite. Its first argument is "-" for lines framedLines knows need no
// escape (clean): those that fit together go in one printf, else each alone. Any other line
// goes alone through awk (bytes, LC_ALL=C), which escapes it and cuts it into parts when it is
// too long for a frame (at a character's start), each part its own printf, the token never in
// awk. A line holding a newline goes as one frame, which the reader shows as plain output. Its
// counts take a character for four bytes, as a shell in a UTF-8 locale counts characters.
var frameFunction = `dv_frames() {
  dv_e=$1
  shift
  dv_n=` + strconv.Itoa(report.FrameWrite+1) + `
  if [ "$dv_e" = - ]; then
    dv_n=0
    for dv_l; do dv_n=$((dv_n + ${#dv_l} * 4 + ` + strconv.Itoa(report.FrameOver) + `)); done
  fi
  if [ "$dv_n" -le ` + strconv.Itoa(report.FrameWrite) + ` ]; then
    for dv_l; do set -- "$@" "$` + ProofVar + `" "$dv_l" "$` + ProofVar + `"; shift; done
    printf '\036%s:%s\037%s\n' "$@"
    return
  fi
  for dv_l; do
    case $dv_e$dv_l in
    *'
'*) dv_n=0 ;;
    -*) dv_n=$((${#dv_l} * 4)) ;;
    *) dv_n=` + strconv.Itoa(report.FrameRoom+1) + ` ;;
    esac
    if [ "$dv_n" -le ` + strconv.Itoa(report.FrameRoom) + ` ]; then
      printf '\036%s:%s\037%s\n' "$` + ProofVar + `" "$dv_l" "$` + ProofVar + `"
    else
      printf '%s\n' "$dv_l" | LC_ALL=C awk -v room=` + strconv.Itoa(report.FrameRoom) + ` '
      BEGIN { for (i = 1; i < 256; i++) o[sprintf("%c", i)] = i }
      {
        s = ""; n = length($0); i = 1
        while (i <= n) {
          b = o[substr($0, i, 1)]; k = 1; u = b
          if (b >= 128) {
            c = o[substr($0, i + 1, 1)]; d = o[substr($0, i + 2, 1)]; e = o[substr($0, i + 3, 1)]; k = 0
            if (b >= 194 && b < 224 && c >= 128 && c < 192) { k = 2; u = (b - 192) * 64 + c - 128 }
            else if (b >= 224 && b < 240 && c >= (b == 224 ? 160 : 128) && c < (b == 237 ? 160 : 192) && d >= 128 && d < 192) { k = 3; u = ((b - 224) * 64 + c - 128) * 64 + d - 128 }
            else if (b >= 240 && b < 245 && c >= (b == 240 ? 144 : 128) && c < (b == 244 ? 144 : 192) && d >= 128 && d < 192 && e >= 128 && e < 192) k = 4
          }
          if (k == 0 || k == 1 && (b < 32 && b != 9 || b == 127) || k == 2 && u < 160) { s = s sprintf("\\x%02x", u); i += k ? k : 1 }
          else if (k == 3 && (u >= 8234 && u <= 8238 || u >= 8294 && u <= 8297)) { s = s sprintf("\\u%04x", u); i += 3 }
          else { s = s substr($0, i, k); i += k }
        }
        k = ":"
        if (length(s) > room) k = "+"
        while (length(s) > room) {
          c = room
          while (c > 0 && substr(s, c + 1, 1) >= "\200" && substr(s, c + 1, 1) < "\300") c--
          if (c == 0) c = room
          print k substr(s, 1, c); s = substr(s, c + 1); k = "-"
        }
        if (k != ":") k = "."
        print k s
      }' | while IFS= read -r dv_l; do printf '\036%s%s\037%s\n' "$` + ProofVar + `" "$dv_l" "$` + ProofVar + `"; done
    fi
  done
}
`

// expands matches what a shell expands or unquotes in a double-quoted word: a parameter, a
// command's output or arithmetic after a dollar sign, a backquote, a backslash.
var expands = regexp.MustCompile("\\$[A-Za-z_{(0-9@*#?!$-]|[`\\\\]")

// clean says whether line, a double-quoted word of shell text, is known before the script runs
// to need no escape: no expansion, only printable ASCII and tabs.
func clean(line string) bool {
	if expands.MatchString(line) {
		return false
	}
	for i := 0; i < len(line); i++ {
		if c := line[i]; c < ' ' && c != '\t' || c > '~' {
			return false
		}
	}
	return true
}

// proofAssign is the assignment that hands a devopsy call the session's token, none in a script
// without the head (a root run's): put before command or exec, never before the head's function,
// whose assignments a shell may keep.
const proofAssign = ProofEnv + `=${` + ProofVar + `:-} `

// framedLines is a script's command saying lines as its own on stderr: framed with the session's
// proof by the head's dv_frames (frameFunction, as report.Frames escapes and frames them, a long
// line in parts), or as they are where the script holds no token (a -t session's, a root run's),
// which has no head's function either. Each line is shell text in double quotes, so its $f
// expands; one that then holds a newline is plain output at the operator, never a line of
// devopsy's. Lines all clean go to dv_frames as needing no escape.
func framedLines(lines ...string) string {
	var args strings.Builder
	mode := "-"
	for _, l := range lines {
		args.WriteString(` "` + l + `"`)
		if !clean(l) {
			mode = "e"
		}
	}
	return `{ if [ -n "${` + ProofVar + `:-}" ]; then dv_frames ` + mode + args.String() + `; else printf '%s\n'` + args.String() + `; fi; } >&2`
}
