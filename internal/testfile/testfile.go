// Package testfile writes the files tests then run.
//
// Rules: the Checks in AGENTS.md.
package testfile

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// Waits is the shell functions a fake waits with on its test (a hold's <file>.go, a session's
// loss, a lock let go, or a process the test ends itself): waitFor <file> [<seconds>] returns
// once the file exists, waitGone <file> [<seconds>] once it does not, waitPidGone <pid>
// [<seconds> [<what>]] once the process is gone (a zombie is there until its parent reaps it),
// waitEnd <dir> only with the test, each once the seconds went by when given, or once the test
// is gone, by its directory
// (a t.TempDir, which its test's end removes: the file's, or waitEnd's dir) or by the test
// binary that wrote the fake (killed or timed out, so no cleanup of its runs): nothing else ends
// a wait its test never ends, and the fake would hold whatever waits on it (a server's script,
// its session, devopsy) past its test and its run.
var Waits = waits(os.Getpid(), bounds)

// bounds is where a wait whose seconds went by first, its file not there (waitFor) or still there
// (waitGone), writes that file's path, and one whose process is still there (waitPidGone) its
// what, else "process <pid>", a line each: a hold its test never let go, which costs the run its
// whole bound (the Checks), where the path's test directory names the test.
var bounds = filepath.Join(os.TempDir(), fmt.Sprintf("devopsy-test-bounds-%d", os.Getpid()))

// BoundsReached is what the waits that reached their bound in this test binary waited on, a
// line each, and empties it: the binary's TestMain fails the run on any.
func BoundsReached() (string, error) {
	data, err := os.ReadFile(bounds)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return string(data), os.Remove(bounds)
}

// waits is Waits for the test binary pid, writing a bound reached to the file reached.
func waits(pid int, reached string) string {
	alive := `kill -0 ` + strconv.Itoa(pid) + ` 2>/dev/null`
	// A bound is one timer, checked with the kill builtin, never the clock read on every poll
	// nor the polls counted: under a parallel suite's load a poll takes several times its sleep,
	// and every fork a poll makes slows every test beside it. The timer counts its seconds a
	// sleep of one at a time, which a load stretches by a fork's time only, and ends with the
	// shell that waits ($$), so a fake killed mid-wait leaves it a second at most; it keeps no
	// descriptor of the fake's, which a reader would wait on, and goes with its wait.
	// waitEnd, which only its test ends, polls once a second through wait, which a trapped
	// signal interrupts at once: a held fake costs a fork a second for its test's whole life.
	return `wf_start() {
  wf_t=
  [ -z "${1:-}" ] || {
    wf_n=$1
    while [ "$wf_n" -gt 0 ] && kill -0 $$ 2>/dev/null; do sleep 1; wf_n=$((wf_n - 1)); done </dev/null >/dev/null 2>&1 &
    wf_t=$!
  }
}
wf_on() { ` + alive + ` && { [ -z "$wf_t" ] || kill -0 "$wf_t" 2>/dev/null; }; }
wf_stop() { [ -z "$wf_t" ] || kill "$wf_t" 2>/dev/null; wf_t=; return 0; }
wf_reached() { [ -n "$wf_t" ] && ! kill -0 "$wf_t" 2>/dev/null && ` + alive + ` && echo "$1" >>` + quote(reached) + ` 2>/dev/null; return 0; }
waitFor() {
  wf_start "${2:-}"
  while [ ! -e "$1" ] && [ -d "${1%/*}" ] && wf_on; do sleep 0.1; done
  [ -e "$1" ] || [ ! -d "${1%/*}" ] || wf_reached "$1"
  wf_stop
}
waitGone() {
  wf_start "${2:-}"
  while [ -e "$1" ] && wf_on; do sleep 0.1; done
  [ ! -e "$1" ] || wf_reached "$1"
  wf_stop
}
waitPidGone() {
  wf_start "${2:-}"
  while kill -0 "$1" 2>/dev/null && wf_on; do sleep 0.1; done
  ! kill -0 "$1" 2>/dev/null || wf_reached "${3:-process $1}"
  wf_stop
}
waitEnd() {
  while [ ! -e "$1/.devopsy-test-end" ] && [ -d "$1" ] && ` + alive + `; do sleep 1 </dev/null >/dev/null 2>&1 & wait $!; done
  return 0
}
`
}

// quote is s as one word of sh.
func quote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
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

// Sha256Sum writes dir/sha256sum where /usr/bin and /bin have none (macOS's
// is shasum): GNU coreutils' sha256sum, as a server's script runs it (a
// line's id). Nothing where the system has one.
func Sha256Sum(dir string) error {
	for _, d := range []string{"/usr/bin", "/bin"} {
		if _, err := os.Stat(filepath.Join(d, "sha256sum")); err == nil {
			return nil
		}
	}
	return Write(filepath.Join(dir, "sha256sum"), []byte("#!/bin/sh\nexec shasum -a 256 \"$@\"\n"), 0o755)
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

// MountFakes are an unshare and a mount for a script that checks a copy of a host's files in a
// mount namespace of its own (the door's drop-in's check), on a test's host root as a user who
// may mount nothing: unshare -m <command>... runs the command, then undoes each mount the fake
// mount made, last first, as a namespace's end does; mount -n -t tmpfs <name> <dir> moves dir
// aside and puts an empty one there, mount -n --bind <from> <dir> a copy of from, each moved
// back by unshare's undo with its parent's time, so the host root's files come back as they
// were. A mount outside the fake unshare fails, as a user's does, and so does one on a directory
// that is not there, or one without -n, which a util-linux mount would record on the host.
var MountFakes = map[string]string{
	"unshare": `#!/bin/sh
[ "$1" = -m ] || { echo "fake unshare: only -m: $*" >&2; exit 64; }
shift
FAKE_MOUNTS=$(mktemp "${TMPDIR:-/tmp}/fake-mounts.XXXXXX") || exit 1
export FAKE_MOUNTS
"$@"
st=$?
awk '{ l[NR] = $0 } END { for (i = NR; i > 0; i--) print l[i] }' "$FAKE_MOUNTS" | sh
rm -f "$FAKE_MOUNTS"
exit "$st"
`,
	"mount": `#!/bin/sh
[ -n "${FAKE_MOUNTS:-}" ] || { echo "mount: only root can do that" >&2; exit 32; }
[ "$1" = -n ] || { echo "fake mount: only -n, which writes nothing on the host (/run/mount): $*" >&2; exit 64; }
shift
case $1 in
  -t) from= dir=$4 ;;
  --bind) from=$2 dir=$3 ;;
  *) echo "fake mount: $*" >&2; exit 64 ;;
esac
[ -d "$dir" ] || { echo "mount: $dir: mount point does not exist" >&2; exit 32; }
ref=$(mktemp "${TMPDIR:-/tmp}/fake-mount-time.XXXXXX") && touch -r "$(dirname "$dir")" "$ref" || exit 32
mv "$dir" "$dir.fake-mount" || exit 32
printf "rm -rf '%s' && mv '%s.fake-mount' '%s' && touch -r '%s' '%s'; rm -f '%s'\n" "$dir" "$dir" "$dir" "$ref" "$(dirname "$dir")" "$ref" >>"$FAKE_MOUNTS"
mkdir "$dir" || exit 32
[ -z "$from" ] || cp -a "$from/." "$dir/" || exit 32
`,
}
