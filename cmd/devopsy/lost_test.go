package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// A run step that exits 255 (drush does, on a PHP error) failed: the
// release went back, which devopsy must not report as a lost
// connection whose release goes on. Fails on v0.42.0: ssh passes the
// script's status on, and sshLost takes every 255 for ssh's own
// (cmd/devopsy/remote.go:380; sync.go:289 for a sync's run step).
func TestRunStepExit255(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, filepath.Join(s.dot, "commands", "deploy"), "#!/bin/sh\n[ -z \"${FAKE_RUN_EXIT:-}\" ] || exit \"$FAKE_RUN_EXIT\"\necho deployed\n", 0o755)
	if out, code := s.run(nil, "@solo", "--release", "--yes"); code != 0 {
		t.Fatalf("first release (%d):\n%s", code, out)
	}
	first := s.current("solo")
	out, code := s.run([]string{"FAKE_RUN_EXIT=255"}, "@solo", "--release", "--yes")
	if code == 0 || s.current("solo") != first {
		t.Fatalf("a failed run step (%d), current %q, was %q:\n%s", code, s.current("solo"), first, out)
	}
	if strings.Contains(out, "connection to @") {
		t.Errorf("a run step exiting 255 reported as a lost connection:\n%s", out)
	}
}

// A session lost on the way (ssh's 255: a network gone, the server
// rebooted) is said by devopsy, as a release's, a sync's and an
// import's are: --export, --destroy, --snapshots export and --snapshots
// import left the operator with ssh's line alone and exit 255, which
// says neither that devopsy's command did not complete nor what may be
// left on the server (an export's services stopped until the server
// notices, a destroy half done, a truncated file on stdout). Found by
// hand (2026-10-27, iptables drops on an OrbStack machine). ssh exits
// 255 too when what it ran on the server was killed outright (SIGKILL,
// the OOM killer), so every one says both, in the same words
// (lostSays), and nothing that holds only for a lost connection (the
// server noticing: after a kill nothing does).
func TestLostSessionSays(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release"); code != 0 {
		t.Fatalf("dev's first release (%d):\n%s", code, out)
	}
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	for _, c := range []struct {
		lost  string
		stdin []byte
		args  []string
	}{
		{"'--export'", nil, []string{"@prod", "--export", "db"}},
		{"'--import'", tarOf(t, map[string]string{"db/ibdata": "rows\n"}), []string{"@prod", "--import", "db", "--yes"}},
		{"tar -C \"$snaps\"", nil, []string{"@prod", "--snapshots", "export", m[1]}},
		{"'receive'", []byte("not a tar"), []string{"@prod", "--snapshots", "import"}},
		{"taking snapshot", nil, []string{"@prod", "--snapshot"}},
		{"'--destroy-data'", nil, []string{"@prod", "--destroy", "--yes"}},
		{"--release-id", nil, []string{"@prod", "--release"}},
		{"--missing-vars", nil, []string{"@prod", "--release"}},
		{"ready for sync in", nil, []string{"@dev", "--sync", "--yes"}},
	} {
		_, errs, code := s.runIO([]string{"FAKE_SSH_LOST=" + c.lost}, c.stdin, c.args...)
		if code != 255 {
			t.Fatalf("%v: the fake lost no session (%d):\n%s", c.args, code, errs)
		}
		if !strings.Contains(errs, "devopsy: error: the connection to @") || !strings.Contains(errs, ", or its devopsy on the server was killed: ") || strings.Contains(errs, "notices") {
			t.Errorf("%v: a session lost on the way (%d) does not say both a lost connection and a kill:\n%s", c.args, code, errs)
		}
	}
}

// A --destroy whose data step fails after it took the containers and
// volumes down (emptying mnt failed, or its devopsy was killed outright
// as the util container emptied it) said "<base> stays as it was": the
// containers and volumes are gone, mnt may be empty, and nothing on the
// server says so (--status shows the release current with no
// containers, a release goes live on what is left). Found by hand
// (2026-10-27): killed on the server while mnt was emptied, the
// container finished emptying it, and devopsy said it stayed as it was.
func TestDestroyDataFailedSays(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	s.logs()
	out, code := s.run([]string{"FAIL_DESTROY=1"}, "@prod", "--destroy", "--yes")
	docker, _ := s.logs()
	if code == 0 || !strings.Contains(docker, " down --volumes") {
		t.Fatalf("the fake failed no destroy after its down (%d):\n%s\n%s", code, out, docker)
	}
	if strings.Contains(out, "stays as it was") {
		t.Errorf("a destroy that took the containers and volumes down, then failed, says its environment stays as it was:\n%s", out)
	}
}

// A --destroy that stopped halfway, its connection lost or its data step
// failed past its down, says how to finish it as a command to copy ($
// ...), but with words after the command ("devopsy @prod --destroy again
// finishes it", "devopsy @prod --destroy finishes it"): copied, they are
// usage errors (--destroy takes --yes and --purge alone). Every other fix
// after "$ " is the command alone.
func TestDestroyHalfwayFixCopies(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	for name, env := range map[string]string{
		"its connection lost":            "FAKE_SSH_LOST_AFTER=--destroy-data",
		"its data step failed past down": "FAIL_DESTROY=1",
	} {
		// Released again: a lost session's destroy ran whole.
		s.releaseProd(nil)
		_, errs, code := s.runIO([]string{env}, nil, "@prod", "--destroy", "--yes")
		if code == 0 {
			t.Fatalf("%s: the destroy went through:\n%s", name, errs)
		}
		fixes := 0
		for _, line := range strings.Split(errs, "\n") {
			_, cmd, ok := strings.Cut(line, report.Bar+"$ ")
			if !ok {
				continue
			}
			fixes++
			words := strings.Fields(cmd)
			if len(words) == 0 || words[0] != "devopsy" {
				t.Errorf("%s: the fix %q is no devopsy command", name, cmd)
				continue
			}
			for _, w := range words[1:] {
				if !strings.HasPrefix(w, "@") && !strings.HasPrefix(w, "-") {
					t.Errorf("%s: the fix %q has words after its command, which copied is a usage error:\n%s", name, cmd, errs)
					break
				}
			}
		}
		if fixes == 0 {
			t.Errorf("%s: no command to copy shown:\n%s", name, errs)
		}
	}
}

// --import <service> --resolved's second session lost on the way, or
// its devopsy on the server killed (ssh's 255 either way), left the
// operator with exit 255 and not a word: whether the import was
// resolved, what runs, that the mark may stay. Found by hand (OrbStack,
// 2026-10-27: the server's devopsy --import --resolved SIGKILLed during
// its owners' step; the mark and the record stayed, the services down).
func TestLostResolvedSays(t *testing.T) {
	t.Parallel()
	s := newImportSetup(t)
	if _, out, code := s.runIO(append(s.env, "FAKE_FAIL_IMPORT=1"), []byte("rows\n"), "@prod", "--import", "db", "--yes"); code == 0 || !s.mark().IsImport() {
		t.Fatalf("a failing import (%d):\n%s", code, out)
	}
	_, errs, code := s.runIO([]string{"FAKE_SSH_LOST='--resolved'"}, nil, "@prod", "--import", "db", "--resolved", "--yes")
	if code != 255 {
		t.Fatalf("the fake lost no session (%d):\n%s", code, errs)
	}
	// Its fix first, then the hint that shows whether the fix is still needed, worded to read
	// after it.
	if !strings.Contains(errs, "devopsy: error:") || !strings.Contains(errs, "devopsy: | to fix it:\ndevopsy: | $ devopsy @prod --import db --resolved\n"+
		"devopsy: | this shows whether its mark is still there:\ndevopsy: | $ devopsy @prod --status\n") {
		t.Errorf("a --resolved whose session was lost (%d) said nothing of devopsy's:\n%s", code, errs)
	}
	// Its devopsy killed as it starts the record: the mark stays, said.
	_, errs, code = s.runIO([]string{"FAKE_KILL_START=1"}, nil, "@prod", "--import", "db", "--resolved", "--yes")
	if code == 0 || !s.mark().IsImport() {
		t.Fatalf("the fake killed no --resolved (%d):\n%s", code, errs)
	}
	if !strings.Contains(errs, "was killed") || !strings.Contains(errs, "$ "+"devopsy @prod --import db --resolved") {
		t.Errorf("a --resolved whose devopsy was killed (%d) says neither so nor how to finish it:\n%s", code, errs)
	}
	if _, errs, code = s.runIO(nil, nil, "@prod", "--import", "db", "--resolved", "--yes"); code != 0 || s.mark() != nil {
		t.Errorf("the --resolved again did not finish it (%d):\n%s", code, errs)
	}
}

// A --destroy whose devopsy --destroy-data is killed outright on the
// server after its down (SIGKILL, the OOM killer, as the util container
// empties mnt) said only "<base> is not removed": the containers,
// volumes and built images gone, mnt maybe emptied, the release still
// current, and no word that it stopped halfway nor how to finish it, as
// a lost session's and a failed data step's say. Found by hand
// (OrbStack, 2026-10-27: devopsy --destroy-data SIGKILLed right after
// compose removed the network).
func TestDestroyDataKilledSays(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	s.logs()
	_, errs, code := s.runIO([]string{"FAKE_KILL_DESTROY=1"}, nil, "@prod", "--destroy", "--yes")
	docker, _ := s.logs()
	if code == 0 || !strings.Contains(docker, " down --volumes") {
		t.Fatalf("the fake killed no destroy after its down (%d):\n%s\n%s", code, errs, docker)
	}
	if !strings.Contains(errs, "halfway") || !strings.Contains(errs, report.Bar+"$ "+"devopsy @prod --destroy") {
		t.Errorf("a destroy whose data step was killed past its down says neither that it stopped halfway nor how to finish it (%d):\n%s", code, errs)
	}
}

// A release or a rollback whose activation is killed outright past its
// switch (SIGKILL, the OOM killer, a reboot) looked like a good one:
// current is its release, but its run step never ran, nothing interrupts
// past the switch, and --log just ends; a killed --rollback run again went
// one release further back. The activation's mark (remote.ActivatingFile)
// says so: --status and --releases name it CUT with what finishes it; a
// --rollback run again finishes the cut one; a release replaces it; a
// sync's run step (the release's own, run again) clears a cut release's.
// The activity log ends each cut operation as cut, where --status finds it,
// once the next script holds the release lock (its sweep).
func TestActivationCutPastSwitch(t *testing.T) {
	t.Parallel()
	if _, err := os.Stat("/proc/self/stat"); err != nil {
		t.Skip("no /proc: the fake finds the activation's shell there")
	}
	s, host := activitySetup(t)
	// The last cut end in the log, as its kind, release, where it was cut and the release
	// current again.
	lastCut := func() string {
		c := ""
		for _, l := range activityLines(t, host) {
			if l.Phase == activity.PhaseEnd && l.Result == activity.ResultCut {
				c = l.Kind + " " + l.Release + " " + l.At + " " + l.Prev
			}
		}
		return c
	}
	s.envConfig("solo", "{rollback: deploy}")
	base := filepath.Join(s.root, "shop", "solo")
	mark := filepath.Join(base, remote.ActivatingFile)
	var ids []string
	for range 3 {
		if out, code := s.run(nil, "@solo", "--release", "--yes"); code != 0 {
			t.Fatalf("release (%d):\n%s", code, out)
		}
		ids = append(ids, strings.TrimPrefix(s.current("solo"), "releases/"))
	}
	if fileExists(mark) {
		t.Fatalf("a release that went through left its mark: %q", readString(mark))
	}

	// A rollback cut past its switch, then run again: finished, current
	// still its target, the release it left marked rolled back.
	out, _ := s.run([]string{"FAKE_KILL_RUN=" + filepath.Join(t.TempDir(), "killed")}, "@solo", "--rollback", "--yes")
	if s.current("solo") != "releases/"+ids[1] || !strings.HasPrefix(readString(mark), ids[1]+"\trollback\t"+ids[2]+"\t") {
		t.Fatalf("a rollback killed past its switch: current %q, mark %q:\n%s", s.current("solo"), readString(mark), out)
	}
	if out, _ := s.run(nil, "@solo", "--status"); !strings.Contains(out, "the rollback to "+ids[1]+" was cut off past its switch: its run step may not have run\n            | to fix it:\n            | finish it:\n            | $ devopsy @solo --rollback\n") {
		t.Errorf("--status after a cut rollback:\n%s", out)
	}
	if out, _ := s.run(nil, "@solo", "--releases"); !strings.Contains(out, ids[1]) || !strings.Contains(out, "  CUT") {
		t.Errorf("--releases after a cut rollback:\n%s", out)
	}
	if c := lastCut(); c != "" {
		t.Errorf("a cut rollback ended before a lock-taker swept it: %s", c)
	}
	// Until then, --activity lists it as cut, by its open record.
	if out, code := s.run(nil, "@solo", "--activity"); code != 0 || !regexp.MustCompile(`\n\S+ \S+ +shop/solo +rollback +cut +`).MatchString(out) {
		t.Errorf("--activity before the sweep (%d):\n%s", code, out)
	}
	out, code := s.run(nil, "@solo", "--rollback", "--yes")
	if code != 0 || s.current("solo") != "releases/"+ids[1] || !strings.Contains(out, "finishing the rollback to "+ids[1]+" from "+ids[2]) || !fileExists(filepath.Join(base, "releases", ids[2], remote.RolledBackFile)) || fileExists(mark) {
		t.Errorf("a rollback over a cut one (%d), current %q, mark %q:\n%s", code, s.current("solo"), readString(mark), out)
	}
	if c := lastCut(); c != "rollback "+ids[1]+" "+activity.AtSwitch+" " {
		t.Errorf("the cut rollback's end: %q", c)
	}
	if out, _ := s.run(nil, "@solo", "--status"); strings.Contains(out, "cut off") {
		t.Errorf("--status after the rollback finished:\n%s", out)
	}

	// A release cut past its switch: named, and a release replaces it.
	out, _ = s.run([]string{"FAKE_KILL_RUN=" + filepath.Join(t.TempDir(), "killed")}, "@solo", "--release", "--yes")
	cut := strings.TrimPrefix(s.current("solo"), "releases/")
	if cut == ids[1] || !strings.HasPrefix(readString(mark), cut+"\trelease\t"+ids[1]+"\t") {
		t.Fatalf("a release killed past its switch: current %q, mark %q:\n%s", cut, readString(mark), out)
	}
	if out, _ := s.run(nil, "@solo", "--status"); !strings.Contains(out, "release "+cut+" was cut off past its switch: its run step may not have run\n            | to fix it:\n            | release it again:\n            | $ devopsy @solo --release\n") {
		t.Errorf("--status after a cut release:\n%s", out)
	}
	if out, code := s.run(nil, "@solo", "--release", "--yes"); code != 0 || fileExists(mark) {
		t.Errorf("a release over a cut one (%d), mark %q:\n%s", code, readString(mark), out)
	}
	if c := lastCut(); c != "release "+cut+" "+activity.AtSwitch+" " {
		t.Errorf("the cut release's end: %q", c)
	}

	// Bug (review round 9): an activation whose run step fails goes back
	// to the release before and restarts it; killed during that restart,
	// its mark still names the release that failed, with current back on
	// the one before. --status then says the rollback to the failed
	// release was cut off past its switch and that --rollback finishes
	// it, while --rollback goes elsewhere (the failed release is no
	// target): the mark is read without checking it names current.
	cur := strings.TrimPrefix(s.current("solo"), "releases/")
	dir := t.TempDir()
	out, _ = s.run([]string{"FAKE_FAIL_ONCE=" + filepath.Join(dir, "failed"), "FAKE_KILL_RUN=" + filepath.Join(dir, "killed")}, "@solo", "--rollback", "--yes")
	// The mark names the restart: current, then the release that failed.
	failed := ""
	if f := strings.Split(readString(mark), "\t"); len(f) > 2 && f[0] == cur && f[1] == "restart" {
		failed = f[2]
	}
	if s.current("solo") != "releases/"+cur || failed == "" || failed == cur || !fileExists(filepath.Join(base, "releases", failed, remote.FailedFile)) {
		t.Fatalf("a rollback whose run step failed, killed in its restart: current %q (want %s), mark %q:\n%s", s.current("solo"), cur, readString(mark), out)
	}
	if out, _ := s.run(nil, "@solo", "--status"); strings.Contains(out, "the rollback to "+failed+" was cut off past its switch") {
		t.Errorf("--status names the failed rollback to %s as cut off, finished by --rollback, while current is %s, whose restart was cut:\n%s", failed, cur, out)
	}
	// It names the restart that was cut instead, on current.
	if out, _ := s.run(nil, "@solo", "--status"); !strings.Contains(out, "the restart of "+cur+" after "+failed+" failed was cut off: its run step may not have run\n            | to fix it:\n            | release it again:\n            | $ devopsy @solo --release\n") {
		t.Errorf("--status does not name the restart of %s that was cut:\n%s", cur, out)
	}
	if out, _ := s.run(nil, "@solo", "--releases"); !strings.Contains(out, "  CUT") {
		t.Errorf("--releases does not mark %s, whose restart was cut, CUT:\n%s", cur, out)
	}
	if out, code := s.run(nil, "@solo", "--release", "--yes"); code != 0 {
		t.Fatalf("a release (%d):\n%s", code, out)
	}
	if c := lastCut(); c != "rollback "+failed+" "+activity.AtRestart+" "+cur {
		t.Errorf("the rollback cut in its restart's end: %q", c)
	}

	// Bug (review round 9): a session lost, or its shell killed, between
	// the switch and SwitchMarker (release-record live, the "current is
	// now" line, followOutput's start) reads as before the switch: the
	// operator says "nothing went live there", while the release is
	// current and cut (its mark there). Here the shell is killed at
	// followOutput's first command, past make_current.
	tailDir := t.TempDir()
	write(t, filepath.Join(tailDir, "tail"), "#!/bin/sh\n"+
		"if [ \"$1\" = --version ] && [ -n \"${FAKE_KILL_SWITCH:-}\" ] && [ ! -e \"$FAKE_KILL_SWITCH\" ]; then : >\"$FAKE_KILL_SWITCH\"; p=$PPID; k=; while [ \"$p\" -gt 1 ]; do [ \"$(tr '\\0' '\\n' </proc/$p/cmdline | sed -n 3p | cut -c1-14)\" != devopsy_needs= ] || k=$p; p=$(cut -d' ' -f4 /proc/$p/stat); done; [ -z \"$k\" ] || kill -KILL $k; exit 0; fi\n"+
		"exec /usr/bin/tail \"$@\"\n", 0o755)
	before := s.current("solo")
	var path, sshCmd string
	for _, kv := range s.env {
		if strings.HasPrefix(kv, "PATH=") {
			path = strings.TrimPrefix(kv, "PATH=")
		}
		if strings.HasPrefix(kv, "DEVOPSY_SSH_COMMAND=") {
			sshCmd = strings.TrimPrefix(kv, "DEVOPSY_SSH_COMMAND=")
		}
	}
	// As ssh does when what it ran on the server is killed outright: 255.
	write(t, filepath.Join(tailDir, "ssh255"), "#!/bin/sh\n"+sshCmd+" \"$@\"\nc=$?\n[ \"$c\" != 137 ] || exit 255\nexit \"$c\"\n", 0o755)
	out, _ = s.run([]string{"PATH=" + tailDir + ":" + path, "DEVOPSY_SSH_COMMAND=" + filepath.Join(tailDir, "ssh255"), "FAKE_KILL_SWITCH=" + filepath.Join(tailDir, "killed")}, "@solo", "--release", "--yes")
	if s.current("solo") == before || !strings.Contains(readString(mark), "\trelease\t") {
		t.Fatalf("a release killed right past its switch: current %q (before %q), mark %q:\n%s", s.current("solo"), before, readString(mark), out)
	}
	if strings.Contains(out, "nothing went live there") {
		t.Errorf("a release killed past its switch, before its marker, says nothing went live, while %s is current and cut:\n%s", s.current("solo"), out)
	}
	if out, code := s.run(nil, "@solo", "--release", "--yes"); code != 0 {
		t.Fatalf("a release (%d):\n%s", code, out)
	}

	// A child's release cut past its switch: its sync runs the release's
	// run step again, which is what it skipped.
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release"); code != 0 {
		t.Fatalf("dev's first release (%d):\n%s", code, out)
	}
	devMark := filepath.Join(s.root, "shop", "dev", remote.ActivatingFile)
	s.run([]string{"FAKE_KILL_RUN=" + filepath.Join(t.TempDir(), "killed")}, "@dev", "--release-no-sync")
	if !strings.Contains(readString(devMark), "\trelease\t") {
		t.Fatalf("dev's release killed past its switch left no mark")
	}
	if out, code := s.run(nil, "@dev", "--sync", "--yes"); code != 0 || fileExists(devMark) {
		t.Errorf("a sync of a child whose release was cut (%d), mark %q:\n%s", code, readString(devMark), out)
	}
	// A full restore cut past its switch is a release whose run step may
	// not have run likewise (its data went in before the switch): the
	// sync's run step finishes it too (review round 9). Staged by hand.
	devCur := strings.TrimPrefix(s.current("dev"), "releases/")
	write(t, devMark, devCur+"\trestore\t"+devCur+"\t20261027000000\n", 0o644)
	if out, code := s.run(nil, "@dev", "--sync", "--yes"); code != 0 || fileExists(devMark) {
		t.Errorf("a sync of a child whose full restore was cut (%d), mark %q:\n%s", code, readString(devMark), out)
	}
}

// cutRollback makes three releases of solo (rollback: deploy, or yaml's)
// and kills the rollback from the third past its switch: current is the
// second, the activation's mark says so. It returns the three ids.
func cutRollback(t *testing.T, s *syncSetup, yaml string) []string {
	t.Helper()
	s.envConfig("solo", yaml)
	var ids []string
	for range 3 {
		if out, code := s.run(nil, "@solo", "--release", "--yes"); code != 0 {
			t.Fatalf("release (%d):\n%s", code, out)
		}
		ids = append(ids, strings.TrimPrefix(s.current("solo"), "releases/"))
	}
	mark := filepath.Join(s.root, "shop", "solo", remote.ActivatingFile)
	out, _ := s.run([]string{"FAKE_KILL_RUN=" + filepath.Join(t.TempDir(), "killed")}, "@solo", "--rollback", "--yes")
	if s.current("solo") != "releases/"+ids[1] || !strings.HasPrefix(readString(mark), ids[1]+"\trollback\t"+ids[2]+"\t") {
		t.Fatalf("a rollback killed past its switch: current %q, mark %q:\n%s", s.current("solo"), readString(mark), out)
	}
	return ids
}

// A --rollback that finishes a cut rollback says "finishing the rollback
// to <id> from <from>", never "rolling back to <id>", which is the line
// the operator's devopsy finds the restored release by to save the
// session's log on the server (rollingBackTo, cmd/devopsy/remote.go's
// save): the finishing rollback's log is never saved, and --log shows
// nothing of it.
func TestCutRollbackFinishedLogSaved(t *testing.T) {
	t.Parallel()
	if _, err := os.Stat("/proc/self/stat"); err != nil {
		t.Skip("no /proc: the fake finds the activation's shell there")
	}
	s := newSyncSetup(t)
	ids := cutRollback(t, s, "{rollback: deploy}")
	out, code := s.run(nil, "@solo", "--rollback", "--yes")
	if code != 0 || !strings.Contains(out, "finishing the rollback to "+ids[1]) {
		t.Fatalf("the rollback finishing the cut one (%d):\n%s", code, out)
	}
	log := readString(filepath.Join(s.root, "shop", "solo", "releases", ids[1], remote.LogFile))
	if !strings.Contains(log, "finishing the rollback to "+ids[1]) || !strings.Contains(log, "rollback exited 0") {
		t.Errorf("the session log of the rollback that finished the cut one was not saved in %s's:\n%s", ids[1], log)
	}
}

// A --rollback that finishes a cut rollback takes $prev for the release
// the cut one left (what it marks rolled back and goes back to when its
// run step fails), but everything before its switch that means "current"
// reads $prev too: a failure there says "nothing changed: current is
// still <the release the cut rollback left>", while current is the cut
// rollback's target (internal/remote/activate.go, RollbackNotLive after
// the cut check); img undo --rollback there puts that release's own
// names back as if it were current.
func TestCutRollbackFinishingSaysCurrent(t *testing.T) {
	t.Parallel()
	if _, err := os.Stat("/proc/self/stat"); err != nil {
		t.Skip("no /proc: the fake finds the activation's shell there")
	}
	s := newSyncSetup(t)
	write(t, filepath.Join(s.dot, "commands", "flaky"), "#!/bin/sh\n## Description: a before step that fails when asked\n[ -z \"${FAKE_FAIL_FLAKY:-}\" ] || exit 3\n", 0o755)
	ids := cutRollback(t, s, "{rollback: {before: [remote: flaky], run: deploy}}")
	out, code := s.run([]string{"FAKE_FAIL_FLAKY=1"}, "@solo", "--rollback", "--yes")
	if code == 0 || !strings.Contains(out, "finishing the rollback to "+ids[1]) || s.current("solo") != "releases/"+ids[1] {
		t.Fatalf("the finishing rollback's before step failing (%d), current %q:\n%s", code, s.current("solo"), out)
	}
	if !strings.Contains(out, "current is still "+ids[1]) || strings.Contains(out, "current is still "+ids[2]) {
		t.Errorf("a finishing rollback that failed before its switch names the wrong release as current (current is %s):\n%s", ids[1], out)
	}
}

// A release over a cut rollback replaces the activation's mark, but
// leaves the release the cut rollback left as it was: never marked
// rolled back, so it stays a live release, counted toward keep and the
// next --rollback's target, where a rollback that ended marks it (the
// docs/releases.md: a later rollback never goes back to a release a rollback
// left). The cut rollback was past its switch: that release was left.
func TestReleaseOverCutRollback(t *testing.T) {
	t.Parallel()
	if _, err := os.Stat("/proc/self/stat"); err != nil {
		t.Skip("no /proc: the fake finds the activation's shell there")
	}
	s := newSyncSetup(t)
	ids := cutRollback(t, s, "{rollback: deploy}")
	base := filepath.Join(s.root, "shop", "solo")
	if out, code := s.run(nil, "@solo", "--release", "--yes"); code != 0 || fileExists(filepath.Join(base, remote.ActivatingFile)) {
		t.Fatalf("a release over a cut rollback (%d):\n%s", code, out)
	}
	if !fileExists(filepath.Join(base, "releases", ids[2], remote.RolledBackFile)) {
		t.Errorf("the release the cut rollback left (%s) is not marked rolled back after a release replaced the cut rollback", ids[2])
	}
	out, code := s.run(nil, "@solo", "--rollback", "--yes")
	if code != 0 || s.current("solo") != "releases/"+ids[1] {
		t.Errorf("a rollback after that (%d) went to %q, not to %s, the cut rollback's target:\n%s", code, s.current("solo"), ids[1], out)
	}
}

// --status's fix for a cut release, --release to release it again,
// whatever else the environment holds: on a child whose release that
// syncs was cut during its copy (the sync's files left, or its mark once
// settled), --release is refused there (UploadScript: nothing released),
// and --sync is what completes the data and runs the run step, which
// clears the mark (HolderScript). The line names a fix that does not run.
func TestCutReleaseFixOnChildWithSyncFiles(t *testing.T) {
	t.Parallel()
	if _, err := os.Stat("/proc/self/stat"); err != nil {
		t.Skip("no /proc: the fake finds the activation's shell there")
	}
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release"); code != 0 {
		t.Fatalf("dev's first release (%d):\n%s", code, out)
	}
	dev := filepath.Join(s.root, "shop", "dev")
	s.run([]string{"FAKE_KILL_RUN=" + filepath.Join(t.TempDir(), "killed")}, "@dev", "--release-no-sync")
	if !strings.Contains(readString(filepath.Join(dev, remote.ActivatingFile)), "\trelease\t") {
		t.Fatalf("dev's release killed past its switch left no mark")
	}
	// Killed during its copy: the sync's files are there too.
	write(t, filepath.Join(dev, remote.SyncStartedFile), "devopsy@one:prod 1.2\n", 0o644)
	status, _ := s.run(nil, "@dev", "--status")
	// The fix is the command under the cut line.
	fix := ""
	if _, after, ok := strings.Cut(status, "its run step may not have run\n"); ok {
		for _, line := range strings.Split(after, "\n") {
			if c, ok := strings.CutPrefix(strings.TrimLeft(line, " |"), "$ "); ok {
				fix = c
				break
			}
		}
	}
	if fix == "" {
		t.Fatalf("--status names no cut release:\n%s", status)
	}
	if out, code := s.run(nil, "@dev", "--release"); code == 0 || !strings.Contains(out, "did not complete") {
		t.Fatalf("a release of a child holding a cut sync's files (%d) was not refused:\n%s", code, out)
	}
	if strings.Contains(fix, "--release ") {
		t.Errorf("--status names --release to finish the cut release, which is refused there (%q); --sync finishes it:\n%s", fix, status)
	}
}

// --status reads the activation's mark alone: an activation killed
// between writing it and make_current (ActivatingFile is written right
// before the switch) leaves a mark naming a release that never went
// live, and --status says that release was cut off past its switch while
// its release line names another as current; --releases checks the mark
// against current and says nothing. The mark is written by hand here:
// the window is two shell commands wide.
func TestStatusCutNotCurrent(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	if out, code := s.run(nil, "@solo", "--release", "--yes"); code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	cur := strings.TrimPrefix(s.current("solo"), "releases/")
	write(t, filepath.Join(s.root, "shop", "solo", remote.ActivatingFile), "20991231235959\trelease\t"+cur+"\t\n", 0o644)
	out, _ := s.run(nil, "@solo", "--status")
	if strings.Contains(out, "20991231235959 was cut off past its switch") {
		t.Errorf("--status says a release that is not current was cut off past its switch (current is %s):\n%s", cur, out)
	}
}

// A --destroy moves the environment aside before removing it
// (removeBase: <base>.rm.<pid>, so a session arriving meanwhile makes a
// new one). Killed outright or rebooted during that rm -rf, the
// directory stays for good: --destroy again, which the lost session's
// message names to finish it, finds nothing at <base> and leaves it, and
// --environments lists it as an environment (its releases/ is there).
// Staged by hand: the move itself, by a pid no process has (past Linux's
// and macOS's highest), since one alive is a --destroy still removing it,
// and a fixed small pid is, now and then, one of the test run's own
// processes.
func TestDestroyCutLeavesMovedBase(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	moved := filepath.Join(s.root, "shop", "prod.rm.2147483646")
	if err := os.Rename(filepath.Join(s.root, "shop", "prod"), moved); err != nil {
		t.Fatal(err)
	}
	if out, code := s.run(nil, "@devopsy@one:", "--environments"); code != 0 || strings.Contains(out, ".rm.") {
		t.Errorf("--environments (%d) lists what a cut destroy left:\n%s", code, out)
	}
	if out, code := s.run(nil, "@prod", "--destroy", "--yes"); code != 0 || fileExists(moved) {
		t.Errorf("a --destroy run again (%d) left what the cut one moved aside, %s:\n%s", code, moved, out)
	}
}

// A session lost past an activation's switch may be its devopsy killed
// there, which --log never shows the end of: the words point to
// --status, which names a cut activation (review round 9). A full
// restore's point of no return is its data step, before its switch.
func TestActivationLostWords(t *testing.T) {
	t.Parallel()
	tg := &remote.Target{Address: "vm1:prod"}
	text := func(u utterance) string {
		return strings.Join(report.Lines(report.ErrorLevel, u.msg, u.details, u.remedies), "\n")
	}
	for _, kind := range []string{"release", "rollback"} {
		w := releaseWords(tg, kind)
		if !strings.Contains(text(w.after.lost(tg)), "--status") {
			t.Errorf("a %s's session lost past its switch does not name --status: %+v", kind, w.after)
		}
	}
	w := restoreWords(tg, false)
	for _, u := range []utterance{w.goesOn, w.after.lost(tg), w.hadGone} {
		if strings.Contains(text(u), "past its switch") {
			t.Errorf("a full restore past its point of no return, writing its data before its switch, says past its switch: %+v", u)
		}
	}
}

// A session whose script fails on a plain command with no error of devopsy's (a link that cannot
// be made on a disk with no free inode, under set -e, the tool's own words the last) is said
// failed by the operator's devopsy, with what that left, a release's and a release's that syncs
// (runSyncSession) alike: the command fails, so an error says so, once, and the operator learns
// that nothing went live.
func TestFailedWithNoErrorSaid(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	before := s.current("prod")
	bin := filepath.Join(t.TempDir(), "bin")
	write(t, filepath.Join(bin, "ln"), "#!/bin/sh\ncase \"$*\" in *-sfn*"+remote.InheritFile+"*) echo \"ln: failed to create symbolic link: No space left on device\" >&2; exit 1 ;; esac\nexec /bin/ln \"$@\"\n", 0o755)
	var path string
	for _, kv := range s.env {
		if p, ok := strings.CutPrefix(kv, "PATH="); ok {
			path = p
		}
	}
	out, code := s.run([]string{"PATH=" + bin + ":" + path}, "@prod", "--release")
	if code == 0 || s.current("prod") != before || strings.Count(out, "devopsy: error: ") != 1 || !strings.Contains(out, "nothing went live there") {
		t.Errorf("a release whose script failed with no error of devopsy's (%d), current %s (was %s):\n%s", code, s.current("prod"), before, out)
	}
	// A release that syncs runs through the sync's session (runSyncSession), which says it too.
	out, code = s.run([]string{"PATH=" + bin + ":" + path}, "@dev", "--release")
	if code == 0 || s.current("dev") != "" || strings.Count(out, "devopsy: error: ") != 1 {
		t.Errorf("a release that syncs whose script failed with no error of devopsy's (%d), current %q:\n%s", code, s.current("dev"), out)
	}
}

// A session lost once its operator answered its beat, its switch's marker never printed, may have
// lost the answer on its way, the script then cancelling: its words say either, never that it
// went live, and name where to see which.
func TestLostAtItsBeatSaysEither(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	before := s.current("prod")
	out, code := s.run([]string{remote.HeartbeatEveryEnv + "=1", "FAKE_SSH_CUT_AT=" + remote.BeatMarker}, "@prod", "--release")
	s.waitReleaseTars()
	if code != sshLost || s.current("prod") != before || !strings.Contains(out, "went on to its switch there or was cancelled") || !strings.Contains(out, "--releases") {
		t.Errorf("a release lost at its beat (%d), current %s (was %s):\n%s", code, s.current("prod"), before, out)
	}
}

// A 130 that is not the operator's interrupt is the server's cancel (its watcher took the session
// for gone: an operator frozen past the quiet time, a one-way stall), which reaches the operator
// where the login shell execs the script (bash): devopsy says how it ended, once, with the words of
// a lost answer. Under dash ssh says 255 and the lost words come instead (skipped).
func TestServersOwn130SaysHowItEnded(t *testing.T) {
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
