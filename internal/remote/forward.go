package remote

import (
	"strconv"

	"github.com/hanoii/devopsy-cli/internal/activity"
)

// ForwardServeFlag is the hidden flag a forward's session runs on the server, in the target's
// current release, as the session's user: `devopsy --forward-serve <service> <port>`. It finds
// the service's container number 1 and execs the relay's docker run (door.Relay), whose stdio
// the session's is from then on.
const ForwardServeFlag = "--forward-serve"

// ForwardScript is devopsy @<target> --forward's session: the target's current release, then
// --forward-serve in place of the shell. Nothing before it reads the session's stdin or writes
// its stdout, which carry the relay's frames: what runs first has stdin from /dev/null and its
// stdout on stderr.
func ForwardScript(t *Target, projectName, service string, port int) string {
	return "set -eu\n{\n" + basePrelude(t, activity.KindForward) + `[ -d "$base/current/.devopsy" ] || { devopsy --say error "$base has no current release: nothing to forward"; exit 1; }
cd "$base/current"
} </dev/null >&2
` + devopsyCall(projectName, []string{ForwardServeFlag, service, strconv.Itoa(port)}, true) + "\n"
}
