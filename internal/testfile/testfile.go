// Package testfile writes the files tests then run.
//
// Rules: the Checks in AGENTS.md.
package testfile

import (
	"os"
	"path/filepath"
	"strconv"
	"syscall"
)

// Waits is the shell functions a fake waits with on its test (a hold's <file>.go, a session's
// loss, a lock let go, or a process the test ends itself): waitFor <file> [<seconds>] returns
// once the file exists, waitGone <file> [<seconds>] once it does not, waitEnd <dir> only with
// the test, each once the seconds went by when given, or once the test is gone, by its directory
// (a t.TempDir, which its test's end removes: the file's, or waitEnd's dir) or by the test
// binary that wrote the fake (killed or timed out, so no cleanup of its runs): nothing else ends
// a wait its test never ends, and the fake would hold whatever waits on it (a server's script,
// its session, devopsy) past its test and its run.
var Waits = waits(os.Getpid())

// waits is Waits for the test binary pid.
func waits(pid int) string {
	alive := `kill -0 ` + strconv.Itoa(pid) + ` 2>/dev/null`
	// A bound is one timer, a sleep of its seconds checked with the kill builtin, never the
	// clock read on every poll nor polls counted: under a parallel suite's load a poll takes
	// several times its sleep, and every fork a poll makes slows every test beside it. The timer
	// keeps no descriptor of the fake's, which a reader would wait on, and goes with its wait.
	// waitEnd, which only its test ends, polls once a second through wait, which a trapped
	// signal interrupts at once: a held fake costs a fork a second for its test's whole life.
	return `wf_start() { wf_t=; [ -z "${1:-}" ] || { sleep "$1" </dev/null >/dev/null 2>&1 & wf_t=$!; }; }
wf_on() { ` + alive + ` && { [ -z "$wf_t" ] || kill -0 "$wf_t" 2>/dev/null; }; }
wf_stop() { [ -z "$wf_t" ] || kill "$wf_t" 2>/dev/null; wf_t=; return 0; }
waitFor() {
  wf_start "${2:-}"
  while [ ! -e "$1" ] && [ -d "${1%/*}" ] && wf_on; do sleep 0.1; done
  wf_stop
}
waitGone() {
  wf_start "${2:-}"
  while [ -e "$1" ] && wf_on; do sleep 0.1; done
  wf_stop
}
waitEnd() {
  while [ ! -e "$1/.devopsy-test-end" ] && [ -d "$1" ] && ` + alive + `; do sleep 1 </dev/null >/dev/null 2>&1 & wait $!; done
  return 0
}
`
}

// Write is os.WriteFile for a file a test runs (a fake, a script), holding
// off every fork of the test binary until the file is closed. A fork while
// it is open for writing hands that descriptor to the child until the
// child execs, and Linux refuses to run a file open for writing ("Text
// file busy", go.dev/issue/22315), so a parallel test's fork could fail
// this test's first call to its fake.
func Write(path string, data []byte, mode os.FileMode) error {
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	return os.WriteFile(path, data, mode)
}

// Flock writes dir/flock where the system has none (macOS): util-linux's
// flock -w <seconds> <fd>, an exclusive lock on a descriptor the caller
// holds open, in perl, so a script a test runs takes its lock as on a
// server. Nothing where the system has one. What dir/flock was goes first,
// never written into: it may be a link to a fake other tests share.
func Flock(dir string) error {
	for _, d := range []string{"/usr/bin", "/bin"} {
		if _, err := os.Stat(filepath.Join(d, "flock")); err == nil {
			return nil
		}
	}
	p := filepath.Join(dir, "flock")
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		return err
	}
	return Write(p, []byte(flockPerl), 0o755)
}

// flockPerl is Flock's flock. Its lock is the descriptor's open file, which
// outlives perl's exit while the caller holds the descriptor.
const flockPerl = `#!/usr/bin/perl
use Fcntl qw(:flock);
use Time::HiRes qw(sleep time);
my (undef, $wait, $fd) = @ARGV;
open(my $fh, ">&=", $fd) or exit 1;
my $end = time + $wait;
until (flock($fh, LOCK_EX | LOCK_NB)) { exit 1 if time >= $end; sleep 0.02; }
exit 0;
`
