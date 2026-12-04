package remote

import (
	"strconv"
	"strings"

	"github.com/hanoii/devopsy-cli/internal/report"
)

// A session's proof (report.ProofReader): every session but a -t one starts by making a token
// on the server, saying it on stderr, and handing it to the devopsy calls of its script alone,
// which frame their own lines with it, so the operator tells the server's devopsy's lines from
// a build's, a step's or a container's that say the same words.

// ProofEnv is the variable a session's token reaches a devopsy call through: set for that call
// alone (the head's devopsy function, devopsyCall), never exported, so no tool the script runs
// gets it, and taken out of its environment by the server's devopsy before anything else.
const ProofEnv = "DEVOPSY_INTERNAL_PROOF"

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
case $` + ProofVar + ` in *[!0-9a-f]*) ` + ProofVar + `= ;; esac
[ ${#` + ProofVar + `} = 32 ] || { ` + ProofVar + `=; ` + echoLine(report.ErrorLevel, "this server made no token for the session from /dev/urandom: nothing ran") + `; exit 1; }
printf '` + report.ProofAnnounce + `%s\n' "$` + ProofVar + `" >&2
`
	if tty {
		token = ProofVar + "=\n"
	} else {
		token += frameFunction
	}
	// Its variable unset first: a shell keeps the export of a name its environment had across an
	// assignment.
	return "unset " + ProofVar + "\n" + token + `devopsy() { ` + ProofEnv + `=$` + ProofVar + ` command devopsy "$@"; }
`
}

// frameFunction is the head's dv_frames, framedLines' writer where the script holds a token: its
// arguments, lines, framed as report.Frames frames them, the same kinds and the same parts cut at
// the same bytes (report.FrameRoom), each write within report.FrameWrite. Lines that fit together
// go in one printf; else each line goes alone, one too long for a frame cut into parts by awk
// (bytes and a character's start, LC_ALL=C), each part its own printf, the token never in awk. A
// line holding a newline goes as one frame, which the reader shows as plain output. Its counts
// take a character for four bytes, as a shell in a UTF-8 locale counts characters.
var frameFunction = `dv_frames() {
  dv_n=0
  for dv_l; do dv_n=$((dv_n + ${#dv_l} * 4 + ` + strconv.Itoa(report.FrameOver) + `)); done
  if [ "$dv_n" -le ` + strconv.Itoa(report.FrameWrite) + ` ]; then
    for dv_l; do set -- "$@" "$` + ProofVar + `" "$dv_l" "$` + ProofVar + `"; shift; done
    printf '\036%s:%s\037%s\n' "$@"
    return
  fi
  for dv_l; do
    case $dv_l in
    *'
'*) dv_n=0 ;;
    *) dv_n=$((${#dv_l} * 4)) ;;
    esac
    if [ "$dv_n" -le ` + strconv.Itoa(report.FrameRoom) + ` ]; then
      printf '\036%s:%s\037%s\n' "$` + ProofVar + `" "$dv_l" "$` + ProofVar + `"
    else
      printf '%s\n' "$dv_l" | LC_ALL=C awk -v room=` + strconv.Itoa(report.FrameRoom) + ` '{
        s = $0; k = ":"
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

// proofAssign is the assignment that hands a devopsy call the session's token, none in a script
// without the head (a root run's): put before command or exec, never before the head's function,
// whose assignments a shell may keep.
const proofAssign = ProofEnv + `=${` + ProofVar + `:-} `

// framedLines is a script's command saying lines as its own on stderr: framed with the session's
// proof by the head's dv_frames (frameFunction, as report.Frames frames them, a long line in
// parts), or as they are where the script holds no token (a -t session's, a root run's), which
// has no head's function either. Each line is shell text in double quotes, so its $f expands;
// one that then holds a newline or a frame's start or end is plain output at the operator, never
// a line of devopsy's.
func framedLines(lines ...string) string {
	var args strings.Builder
	for _, l := range lines {
		args.WriteString(` "` + l + `"`)
	}
	return `{ if [ -n "${` + ProofVar + `:-}" ]; then dv_frames` + args.String() + `; else printf '%s\n'` + args.String() + `; fi; } >&2`
}
