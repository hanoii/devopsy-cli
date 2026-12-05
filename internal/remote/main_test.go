package remote

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// realDevopsy is this checkout's devopsy, built once: release scripts call
// it for their images (--images), whose rules the tests check through
// the scripts too.
var realDevopsy string

// startWait bounds a test's wait for what it then acts on (a script
// waiting for a lock, an image pulled): it only decides how soon a test
// that never gets there fails, so it is long, for a loaded machine (the
// tests run in parallel, and macOS takes seconds then for the first
// exec of each fake script). What a test checks keeps its own bound.
const startWait = time.Minute

func TestMain(m *testing.M) {
	if host := os.Getenv(promptCancelEnv); host != "" {
		promptCancelHelper(host) // TestSSHCancelAtAPassphrasePromptRestoresTheTerminal
	}
	dir, err := os.MkdirTemp("", "devopsy-remote-test")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	realDevopsy = filepath.Join(dir, "devopsy")
	cmd := exec.Command("go", "build", "-o", realDevopsy, "../../cmd/devopsy")
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "building devopsy:", err)
		os.Exit(1)
	}
	// The proof's leak check, in process: a session's frame or announcement shown unread, or a
	// line of devopsy's shown unproven, fails the run.
	proofLeaks = filepath.Join(dir, "proof-leaks")
	code := m.Run()
	if leaks, err := os.ReadFile(proofLeaks); err == nil && len(leaks) > 0 {
		fmt.Fprintf(os.Stderr, "a session's frame, announcement or line of devopsy's passed its reader unproven:\n%s", leaks)
		code = 1
	}
	// A fake's wait whose bound came first: a hold its test never let go, which costs every run
	// that bound (Checks).
	if reached, err := testfile.BoundsReached(); err != nil || reached != "" {
		fmt.Fprintf(os.Stderr, "fakes' waits reached their bound, their holds never let go by their tests (%v):\n%s", err, reached)
		code = 1
	}
	if bin, err := varsBin(); err == nil {
		_ = os.Chmod(bin, 0o755) // read-only, so RemoveAll could not empty it
	}
	os.RemoveAll(dir)
	os.Exit(code)
}

// sayCase is a fake devopsy's lines passing --say to the real one, and readying
// shared/mnt as the real one does for whoever has the socket.
func sayCase() string {
	// A step's words through RunStepFlag are the step's own, as the real one execs them (runStep).
	return "[ \"$1\" != " + RunStepFlag + " ] || shift\n" + "if [ \"$1\" = --mnt-ready ]; then mkdir -p \"$2/shared/mnt\"; exit 0; fi\n" + "[ \"$1\" != " + SayFlag + " ] || exec " + Quote(realDevopsy) + " \"$@\"\n" +
		// The activity's writer is the real one: with no server set up, it writes nothing and its
		// start says so, so a script runs as on a server with no log. With FAKE_ACTIVITY, a test
		// reading what the script asks of it, its calls go there, one a line, each written.
		"if [ \"$1\" = " + ActivityWriteFlag + " ]; then\n" +
		"  [ -z \"${FAKE_ACTIVITY:-}\" ] || { shift; printf '%s\\n' \"$*\" >>\"$FAKE_ACTIVITY\"; exit 0; }\n" +
		"  exec " + Quote(realDevopsy) + " \"$@\"\nfi\n"
}
