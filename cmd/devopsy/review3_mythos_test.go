package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// m3DoorRun runs the door's compose of verb in a helper process (doorComposeHelper) on file,
// from the directory at, and gives its output and the lines the log at log holds after it.
func m3DoorRun(t *testing.T, dir, log, file, at, verb string) (string, []activity.Line) {
	t.Helper()
	c := exec.Command(os.Args[0], "-test.run", "^$")
	c.Env = append(os.Environ(), "DEVOPSY_TEST_DOOR_COMPOSE="+dir, "DEVOPSY_TEST_DOOR_ACTIVITY="+log, "DEVOPSY_TEST_DOOR_LOG="+filepath.Join(dir, "refused.log"),
		"DEVOPSY_TEST_DOOR_VERB="+verb, "DEVOPSY_TEST_DOOR_ASKED="+strings.Fields(verb)[0], "DEVOPSY_TEST_DOOR_FILE="+file, "DEVOPSY_TEST_DOOR_DIR="+at,
		"PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, _ := c.CombinedOutput()
	return string(out), activityLinesAt(t, log)
}

// BUG (review 3, Mythos): a compose word's line takes its release from the name of the
// directory its caller ran it from, <tree>/<environment>/releases/<name>/code, whatever that
// name is (releaseOf), where a release's id has one form (remote.ReleaseIDFormat). A project
// user that makes such a directory with a name of 200 bytes that JSON writes as six each (<, a
// control byte) has every line of its compose words cut past the door's cap, and the cut drops
// the service before the release (dropOptional's order): its exec's line names no service, and
// since the count key is read from the line as cut, its execs into every service of the
// environment are one key, the second one only counted. The service an exec enters, which the
// door checked and the caller cannot choose, is unsaid by a name the caller chose.
func TestReview3MythosAReleasesNameNeverUnnamesAnExecsService(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	doorImageFake(t, dir)
	write(t, filepath.Join(dir, "sudo"), "#!/bin/sh\nshift 5\n[ \"$1\" = real ] || exit 1\nprintf '%s\\n' \"$2\"\n", 0o755)
	fakeManifest(t, dir, plainManifest("private"), "registry.example.com/blog/private:1")
	service := `{"image":"registry.example.com/blog/private:1","user":"10001:10001","security_opt":["no-new-privileges"]}`
	file := `{"name":"shop-prod","services":{"web":` + service + `,"db":` + service + `}}`
	for _, c := range []struct{ what, release string }{
		{"a release's id", "20261019214911"},
		{"a name of the caller's", strings.Repeat("<", 200)},
	} {
		if remote.ReleaseIDFormat.MatchString(c.release) != (c.what == "a release's id") {
			t.Fatalf("%s: the test's own release name", c.what)
		}
		log := filepath.Join(dir, c.what+".log")
		write(t, log, "", 0o600)
		at := filepath.Join(dir, "prod", "releases", c.release, "code")
		if err := os.MkdirAll(at, 0o755); err != nil {
			t.Fatal(err)
		}
		var execs []activity.Line
		for _, into := range []string{"web", "db"} {
			out, ls := m3DoorRun(t, dir, log, file, at, "exec "+into+" true")
			if !strings.Contains(out, "ARGS: compose ") {
				t.Fatalf("%s: exec %s did not go through:\n%s", c.what, into, out)
			}
			execs = nil
			for _, l := range ls {
				if l.Kind == activity.KindCompose && l.Verb == "exec" {
					execs = append(execs, l)
				}
			}
		}
		if len(execs) != 2 || execs[0].Service != "web" || execs[1].Service != "db" {
			t.Errorf("from a directory named for %s, execs into web then db wrote %d lines, of services %q: want one each, naming its service",
				c.what, len(execs), m3Services(execs))
		}
	}
}

// m3Services are the services ls name, in their order.
func m3Services(ls []activity.Line) []string {
	var names []string
	for _, l := range ls {
		names = append(names, l.Service)
	}
	return names
}

// Every spelling of what stops or removes, at the door, with the log taking no write: a stop
// that can run or time something of the caller's (a time typed in any form compose reads it, a
// signal named, a pre_stop hook on any service of the file, whichever one the word names) is
// refused for now, as a start is, and what only stops or removes goes through, by a file or by
// the project's name alone. A spelling compose would read another way than the door does (a
// value joined to its flag, a cluster out of the list, a flag's other name, what follows --) is
// no request at all. In a helper process (doorComposeHelper).
func TestReview3MythosEverySpellingOfAStopIsClassedAtTheDoor(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	doorImageFake(t, dir)
	write(t, filepath.Join(dir, "sudo"), "#!/bin/sh\nshift 5\n[ \"$1\" = real ] || exit 1\nprintf '%s\\n' \"$2\"\n", 0o755)
	fakeManifest(t, dir, plainManifest("private"), "registry.example.com/blog/private:1")
	log := filepath.Join(dir, "activity.log")
	service := func(more string) string {
		return `{"image":"registry.example.com/blog/private:1","user":"10001:10001","security_opt":["no-new-privileges"]` + more + `}`
	}
	plain := `{"name":"shop-prod","services":{"web":` + service("") + `,"db":` + service("") + `}}`
	// The hook on another service than the one a word names.
	hooked := `{"name":"shop-prod","services":{"web":` + service("") + `,"db":` + service(`,"pre_stop":[{"command":["true"]}]`) + `}}`
	const byName = ""
	// run asks the door for verb under file, or for a down of the project's name alone with
	// verb's flags (byName), the log taking lines or not: whether compose ran, what the door
	// said and the lines it wrote.
	run := func(taken bool, file, verb string) (bool, string, []activity.Line) {
		t.Helper()
		_ = os.Chmod(log, 0o600)
		write(t, log, "", 0o600)
		if !taken {
			if err := os.Chmod(log, 0o400); err != nil {
				t.Fatal(err)
			}
		}
		c := exec.Command(os.Args[0], "-test.run", "^$")
		c.Env = append(os.Environ(), "DEVOPSY_TEST_DOOR_COMPOSE="+dir, "DEVOPSY_TEST_DOOR_ACTIVITY="+log, "DEVOPSY_TEST_DOOR_LOG="+filepath.Join(dir, "refused.log"),
			"PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		if file == byName {
			c.Env = append(c.Env, "DEVOPSY_TEST_DOOR_DOWN="+verb, "DEVOPSY_TEST_DOOR_ASKED=down")
		} else {
			c.Env = append(c.Env, "DEVOPSY_TEST_DOOR_FILE="+file, "DEVOPSY_TEST_DOOR_VERB="+verb, "DEVOPSY_TEST_DOOR_ASKED="+strings.Fields(verb)[0])
		}
		out, _ := c.CombinedOutput()
		_ = os.Chmod(log, 0o600)
		return strings.Contains(string(out), "ARGS: compose "), string(out), activityLinesAt(t, log)
	}
	for _, c := range []struct {
		what, file string
		through    []string
		forNow     []string
	}{
		{"a file with no hook", plain,
			[]string{"rm -f -s -v", "down --rmi=local"},
			[]string{"stop --timeout=5", "stop web -t 5", "down -t=0", "kill -s=KILL web"}},
		{"a file with a pre_stop hook on db", hooked,
			[]string{"rm -f -v web"},
			[]string{"stop web", "rm -v -s -f", "rm -fsv web"}},
		{"the project's name alone", byName,
			[]string{"-v"},
			[]string{"-t=5"}},
	} {
		for _, verb := range c.through {
			if ran, out, _ := run(false, c.file, verb); !ran {
				t.Errorf("%s: %q with its line not taken, want it through, it only stops or removes:\n%s", c.what, verb, out)
			}
		}
		for _, verb := range c.forNow {
			// Refused for the log's sake, with the code for the admin, and nothing else wrong
			// with it: through once its line is taken, the last one written before compose.
			if ran, out, _ := run(false, c.file, verb); ran || !strings.Contains(out, report.ActivityUnwritten.ID) {
				t.Errorf("%s: %q with its line not taken: compose run %v, want it refused for now with %s:\n%s", c.what, verb, ran, report.ActivityUnwritten.ID, out)
			}
			if ran, out, ls := run(true, c.file, verb); !ran || len(ls) == 0 || ls[len(ls)-1].Kind != activity.KindCompose {
				t.Errorf("%s: %q with its line taken: compose run %v, lines %+v, want it through, its line last:\n%s", c.what, verb, ran, ls, out)
			}
		}
	}
	for _, verb := range []string{"kill --signal HUP", "kill -sHUP", "stop -t5", "stop -- web", "rm -sf"} {
		ran, out, ls := run(true, plain, verb)
		if ran || len(ls) != 1 || ls[0].Kind != activity.KindDoorRefused || ls[0].Exit == nil || *ls[0].Exit != doorAskRefused {
			t.Errorf("%q: compose run %v, lines %+v, want no request of the door's, refused to fix (%d):\n%s", verb, ran, ls, doorAskRefused, out)
		}
	}
}
