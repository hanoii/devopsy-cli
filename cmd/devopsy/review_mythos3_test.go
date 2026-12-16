package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
)

// noInodeSince is the environment of a run on a disk with no free inode from the moment the file
// since is there (the run step's FAKE_FAIL_ONCE: the step that fails is the one that filled it):
// whatever needs a new inode fails from then on, a new file (touch) as a new link (ln), where
// markFailing fails the failed mark's touch alone; a rename still goes (mv), as on such a disk.
func noInodeSince(t *testing.T, s *syncSetup, since string) []string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "bin")
	for name, real := range map[string]string{"touch": "/usr/bin/touch", "ln": "/bin/ln"} {
		write(t, filepath.Join(bin, name), "#!/bin/sh\nif [ -e "+remote.Quote(since)+" ]; then echo \""+name+": cannot create: No space left on device\" >&2; exit 1; fi\nexec "+real+" \"$@\"\n", 0o755)
	}
	for _, kv := range s.env {
		if p, ok := strings.CutPrefix(kv, "PATH="); ok {
			return []string{"PATH=" + bin + ":" + p, "FAKE_FAIL_ONCE=" + since}
		}
	}
	return nil
}

// Review round 3 (mythos3), bug: 61d47f6 marks a failed release through its spare so that, on a
// disk with no free inode, the release before comes back "as usual". On that disk the way back
// needs a new inode too: make_current's ln of current.new. The run step failed, the mark is
// made by its rename, the activating mark is rewritten to name the release before as restarted,
// and the ln then ends the shell under set -e: current stays on the failed release, marked
// failed, with whatever its run step left running, and the activating mark names another
// release than current, which --status and --releases read as an activation still before its
// switch. Nothing names the cut: the operator's devopsy sends its reader to --status for
// "whether it was cut off", which says nothing of it. Before the spare the same disk ended in
// the mark's touch, said, the release left as one cut off past its switch, which --status
// named with what finishes it. Either end is one a reader can act on: the release before
// current again, or the cut named.
func TestReviewMythos3NoInodePastSwitchLeavesTheCutUnnamed(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	good := s.current("prod")
	out, code := s.run(noInodeSince(t, s, filepath.Join(t.TempDir(), "failed-once")), "@prod", "--release")
	now := s.current("prod")
	base := filepath.Join(s.root, "shop", "prod")
	mark := readString(filepath.Join(base, remote.ActivatingFile))
	if code == 0 || !strings.Contains(out, "No space left on device") {
		t.Fatalf("a release whose run step failed on a disk with no free inode (%d), current %s (was %s), mark %q:\n%s", code, now, good, mark, out)
	}
	status, _ := s.run(nil, "@prod", "--status")
	releases, _ := s.run(nil, "@prod", "--releases")
	if now != good && !strings.Contains(status, "cut off") {
		t.Errorf("a release whose run step failed on a disk with no free inode: current is %s, the failed release (failed mark there: %v), never back to %s, the activating mark %q names another release than current, and --status names no cut:\n%s\n--releases:\n%s\nthe release's output:\n%s",
			now, fileExists(filepath.Join(base, now, remote.FailedFile)), good, mark, status, releases, out)
	}
}

// Review round 3 (mythos3), bug: the spare's creation at an activation's fetch
// (`: >>"$rel/devopsy-failed.spare" 2>/dev/null || true`) is written to go on without a spare
// when it cannot be made, markFailed then falling back to the mark's touch. In dash a
// redirection that fails on a special builtin (:) ends the shell, whatever follows it: the
// `|| true` never runs, and the activation ends there with the shell's own words, exit 2, no
// error of devopsy's, outside not_live (logMade makes its file in a subshell for this). Here a
// rollback whose target's spare cannot be made (a directory in its place, standing for any
// failure to create it: on a real disk, the last inode gone to the server log made right
// before): it goes on, its target current.
func TestReviewMythos3SpareNotMadeGoesOn(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	conf := filepath.Join(s.dot, "config.yaml")
	write(t, conf, strings.Replace(readString(conf), "  release: deploy\n", "  release: deploy\n  rollback: deploy\n", 1), 0o644)
	s.releaseProd(nil)
	target := s.current("prod")
	s.releaseProd(nil)
	spare := filepath.Join(s.root, "shop", "prod", target, remote.FailedSpareFile)
	if err := os.Remove(spare); err != nil {
		t.Fatalf("the uploaded release's spare: %v", err)
	}
	if err := os.Mkdir(spare, 0o755); err != nil {
		t.Fatal(err)
	}
	out, code := s.run(nil, "@prod", "--rollback", "--yes")
	if code != 0 || s.current("prod") != target {
		t.Errorf("a rollback whose target's spare cannot be made (%d), current %s, want %s: the spare is a spare, and its creation's `|| true` goes on without it:\n%s", code, s.current("prod"), target, out)
	}
}

// Review round 3 (mythos3), bug: sayEnded (b69eb1a) leaves every 130 unsaid as "the interrupt's,
// said by its caller", by the code alone. A 130 is also the server's own: an activation's watcher
// that took its session for gone (nothing on its stdin for the quiet time: an operator frozen
// past it, a laptop asleep, a stall one way) cancels the fetch, says so only in the server's
// log, since nobody is taken to read the session, and exits 130. Where the connection is still
// there (and the login shell execs the script, bash: under dash the watcher's signal ends the
// login shell too and ssh says 255, the lost words) that 130 reaches an operator who took no
// interrupt, and whose devopsy then exits 130 with no word of how the release ended: the one
// end left where "a command that fails says an error". c95e086 alone said it ("failed (130)
// before the switch ... nothing went live there"); liveSession knows whether it took an
// interrupt (interrupted), which is what the silence is for. The login shell here is bash, as
// on macOS, where TestBeatMarkerAnswered sees this 130.
func TestReviewMythos3ServersOwn130SaysHowItEnded(t *testing.T) {
	t.Parallel()
	if _, err := os.Stat("/bin/bash"); err != nil {
		t.Skip("no bash for the login shell")
	}
	s := newSyncSetup(t)
	bin := filepath.Join(t.TempDir(), "bin")
	write(t, filepath.Join(bin, "sh"), "#!/bin/bash\nexec /bin/bash \"$@\"\n", 0o755)
	var path string
	for _, kv := range s.env {
		if p, ok := strings.CutPrefix(kv, "PATH="); ok {
			path = p
		}
	}
	out, code := s.run([]string{remote.HeartbeatEveryEnv + "=1", "FAKE_SILENT=1", "PATH=" + bin + ":" + path}, "@prod", "--release")
	if code != 130 {
		t.Skipf("the session ended %d, not the server's own 130 (a login shell that forks the script):\n%s", code, out)
	}
	if s.current("prod") != "" || strings.Count(out, "devopsy: error: ") != 1 {
		t.Errorf("a release its server cancelled, its session taken for gone (%d, current %q), ended on no word of the operator's devopsy, which took no interrupt:\n%s", code, s.current("prod"), out)
	}
}
