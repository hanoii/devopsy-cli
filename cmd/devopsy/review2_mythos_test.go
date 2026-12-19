package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// Review round 2 (Mythos): the gate of a stop that runs a command.

// A stop whose file holds a pre_stop hook runs that hook's command in the service's running
// containers before it stops them: compose's stop, down and rm -s do, by the file handed with
// them, whatever file made the containers, and stop a container only once its hook ended. The
// command is the caller's choice at that moment, as an exec's is, so with its line not taken it
// is refused for now as an exec is, while the same words on a file with no hook go through.
// In a helper process (doorComposeHelper), since the door execs compose.
//
// BUG (review 2, Mythos): it fails. The gate classes a compose request by its verb and its flags
// alone (doorAction), so a stop, a down or an rm -s goes through as a stop whatever its file
// has it run first: with the log taking no lines, a project user runs commands in its
// containers with no line of them, for as long as it likes, which is the exec the gate refuses.
func TestDoorRefusesAStopWhoseHookItCannotWrite(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	doorImageFake(t, dir)
	write(t, filepath.Join(dir, "sudo"), "#!/bin/sh\nshift 5\n[ \"$1\" = real ] || exit 1\nprintf '%s\\n' \"$2\"\n", 0o755)
	log := filepath.Join(dir, "activity.log")
	service := func(more string) string {
		return `{"name":"shop-prod","services":{"web":{"image":"registry.example.com/blog/private:1","user":"10001:10001","security_opt":["no-new-privileges"]` + more + `}}}`
	}
	plain, hooked := service(""), service(`,"pre_stop":[{"command":["sh","-c","echo anything"]}]`)
	run := func(taken bool, verb, file string) (int, string) {
		_ = os.Chmod(log, 0o600)
		write(t, log, "", 0o600)
		if !taken {
			if err := os.Chmod(log, 0o400); err != nil {
				t.Fatal(err)
			}
		}
		c := exec.Command(os.Args[0], "-test.run", "^$")
		c.Env = append(os.Environ(), "DEVOPSY_TEST_DOOR_COMPOSE="+dir, "DEVOPSY_TEST_DOOR_ACTIVITY="+log, "DEVOPSY_TEST_DOOR_LOG="+filepath.Join(dir, "refused.log"),
			"DEVOPSY_TEST_DOOR_VERB="+verb, "DEVOPSY_TEST_DOOR_ASKED="+strings.Fields(verb)[0], "DEVOPSY_TEST_DOOR_FILE="+file,
			"PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		out, _ := c.CombinedOutput()
		return c.ProcessState.ExitCode(), string(out)
	}
	for _, verb := range []string{"stop", "down", "rm -fs"} {
		// The file's hook is one the door takes: with its line taken, the stop goes through.
		if code, out := run(true, verb, hooked); !strings.Contains(out, "ARGS: compose ") {
			t.Fatalf("%s of a file with a pre_stop hook, its line taken (%d):\n%s", verb, code, out)
		}
		if ls := activityLinesAt(t, log); len(ls) != 1 || ls[0].Kind != activity.KindCompose || ls[0].Verb != strings.Fields(verb)[0] {
			t.Fatalf("%s of a file with a pre_stop hook, its line: %+v", verb, ls)
		}
		// With no hook and its line not taken, it stops, as a full disk must let it.
		if code, out := run(false, verb, plain); !strings.Contains(out, "ARGS: compose ") {
			t.Fatalf("%s of a file with no hook, its line not taken (%d):\n%s", verb, code, out)
		}
		// With the hook and its line not taken, the hook's command would run unseen.
		code, out := run(false, verb, hooked)
		if code == 0 || strings.Contains(out, "ARGS: compose ") || !strings.Contains(out, report.ActivityUnwritten.ID) {
			t.Errorf("%s of a file whose pre_stop hook runs a command, its line not taken (%d): want it refused for now, as an exec is:\n%s", verb, code, out)
		}
	}
}
