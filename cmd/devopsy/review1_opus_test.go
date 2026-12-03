package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Review round 1 (Opus), bug: the sweep words a full restore cut outright in its data step,
// past its first write, as "cut off before its switch: nothing live changed" (sweptAt's
// AtBefore, by current alone), while the restore mark it left says its data may be partial
// and the set stays down, which --status says: the two disagree, and the log claims nothing
// live changed when the live data did.
func TestReview1OpusSweepRestoreCutInItsData(t *testing.T) {
	t.Parallel()
	env, host := activityHost(t)
	gone := exec.Command("true")
	if err := gone.Run(); err != nil {
		t.Fatal(err)
	}
	dead := gone.Process.Pid
	base := t.TempDir()
	// Current is still the release before; the restore's release, r2, never went live, and its
	// data step left the restore mark, as markIncomplete writes it past its first write.
	if err := os.Symlink(filepath.Join("releases", "r1", remote.CodeDir), filepath.Join(base, "current")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(base, remote.SyncIncompleteFile), remote.IncompleteLine("2026-12-01 14:02:11", "s1", remote.IncompleteRestore, "it failed or was cut after its first write: its data may be partial"), 0o600)
	record := filepath.Join(base, activity.RecordName(activity.KindRestore, dead))
	write(t, record, `{"t":"2026-12-01T14:02:11.412Z","kind":"restore","phase":"start","release":"r2","snapshot":"s1","pid":`+strconv.Itoa(dead)+"}\n", 0o600)
	before := len(activityLines(t, host))
	if out, code := activityWrite(t, env, "sweep", base); code != 0 || out != "" {
		t.Fatalf("(%d): %q", code, out)
	}
	ls := activityLines(t, host)
	if len(ls) != before+1 {
		t.Fatalf("%d lines, want one more", len(ls)-before)
	}
	if l := ls[len(ls)-1]; l.Result != activity.ResultCut || l.At == activity.AtBefore || strings.Contains(l.Msg, "nothing live changed") {
		t.Errorf("a restore cut past its data's first write, its mark kept, is said as: at %q, %q", l.At, l.Msg)
	}
}

// Review round 1 (Opus), bug: --prepare-release writes the role note ("role proxy taken by
// shop/pf") as the release's prepare runs, before every check and step that can still stop it,
// so a release that never goes live, nothing of it started, leaves a note in the log that it
// took the role: the note claims a change that did not happen.
func TestReview1OpusRoleNoteOfAReleaseNotLive(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	write(t, filepath.Join(s.dot, "compose.yaml"), "services:\n  app:\n    image: x\n    labels: [devopsy.role=proxy]\n  db:\n    image: y\n", 0o644)
	write(t, filepath.Join(s.dot, "config.yaml"), strings.Replace(readString(filepath.Join(s.dot, "config.yaml")), "  solo: {}\n", "  solo: {}\n  pf: {release: {prepare: [failprep], run: deploy}}\n", 1), 0o644)
	write(t, filepath.Join(s.dot, "commands", "failprep"), "#!/bin/sh\n## Description: a prepare step that fails\nexit 1\n", 0o755)
	// The role's holders asked of Docker: none runs.
	shared, err := syncBinOnce()
	if err != nil {
		t.Fatal(err)
	}
	replaceFake(t, filepath.Join(filepath.Dir(s.root), "bin", "docker"), "#!/bin/sh\ncase \"$*\" in \"ps --filter label=devopsy.role=\"*) exit 0 ;; esac\nexec "+remote.Quote(filepath.Join(shared, "docker"))+" \"$@\"\n")
	before := len(activityLines(t, host))
	out, code := s.run(nil, "@pf", "--release")
	ls := activityLines(t, host)[before:]
	var ended, role bool
	for _, l := range ls {
		ended = ended || (l.Kind == activity.KindRelease && l.Phase == activity.PhaseEnd && l.Result == activity.ResultFailed)
		role = role || l.Kind == activity.KindRole
	}
	if code == 0 || !ended {
		t.Fatalf("the release did not fail in its prepare step (%d): %+v\n%s", code, ls, out)
	}
	if role {
		t.Errorf("a release that failed before its switch wrote a role note: %q", opsSummary(t, activityLines(t, host), before))
	}
}
