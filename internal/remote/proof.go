package remote

import (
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

// proofVar is the head's shell variable holding the session's token, never exported.
const proofVar = "dv_proof"

// proofHead starts every session's script, ahead of anything a project runs: its token, 16
// random bytes as 32 hex digits made on the server, said once on stderr (report.ProofAnnounce),
// and a devopsy function handing it to each devopsy the script calls by name; a server that
// makes no token says so and runs nothing. A -t session's is the same with no token: its
// terminal is its command's own, and nothing there is proven. The token is never in the
// script's text nor in a command's arguments, which every user of the host may read
// (/proc/<pid>/cmdline).
func proofHead(tty bool) string {
	token := proofVar + `=$(od -An -N16 -tx1 /dev/urandom 2>/dev/null | tr -d ' \n')
case $` + proofVar + ` in *[!0-9a-f]*) ` + proofVar + `= ;; esac
[ ${#` + proofVar + `} = 32 ] || { ` + proofVar + `=; ` + echoLine(report.ErrorLevel, "this server made no token for the session from /dev/urandom: nothing ran") + `; exit 1; }
printf '` + report.ProofAnnounce + `%s\n' "$` + proofVar + `" >&2
`
	if tty {
		token = proofVar + "=\n"
	}
	return token + `devopsy() { ` + ProofEnv + `=$` + proofVar + ` command devopsy "$@"; }
`
}

// proofAssign is the assignment that hands a devopsy call the session's token, none in a script
// without the head (a root run's): put before command or exec, never before the head's function,
// whose assignments a shell may keep.
const proofAssign = ProofEnv + `=${` + proofVar + `:-} `

// framedLines is a script's command saying lines as its own on stderr: each a frame of the
// session's proof (report.Frames, a line's kind), all in one printf, or as they are where the
// script holds no token (a -t session's, a root run's). Each line is shell text in double quotes,
// so its $f expands; one that then holds a newline or a frame's start or end is plain output at
// the operator, never a line of devopsy's.
func framedLines(lines ...string) string {
	var framed, plain strings.Builder
	for _, l := range lines {
		framed.WriteString(` "$` + proofVar + `" "` + l + `" "$` + proofVar + `"`)
		plain.WriteString(` "` + l + `"`)
	}
	return `{ if [ -n "${` + proofVar + `:-}" ]; then printf '\036%s:%s\037%s\n'` + framed.String() + `; else printf '%s\n'` + plain.String() + `; fi; } >&2`
}
