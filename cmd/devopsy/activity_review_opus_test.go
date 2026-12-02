package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/setup"
)

// Review round 1 (Opus), bug: --server-info shows W0016 only inside `!a.FileMissing`
// (setupInfoEntries), so the log gone from its directory, the first cause docs/codes.md names
// for W0016, hides the warning while lines are being counted as not taken.
func TestReviewOpusServerInfoWarnsW0016WithTheLogGone(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes", "--root", s.root); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if err := os.Remove(filepath.Join(host, activity.Path)); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(filepath.Dir(s.root), "home", activityUnwritten), "xx", 0o600)
	out, _ := s.run(nil, "@devopsy@one:", "--server-info")
	if !strings.Contains(out, "W0016") || !strings.Contains(out, "2 of devopsy's lines were not taken") {
		t.Errorf("no W0016 with the log gone and 2 lines counted:\n%s", out)
	}
}

// Review round 1 (Opus), bug: the same refusal before anything changed (Docker not
// answering, every step stopped) is `refused` on --server-setup's line and `failed` on
// --upgrade's, since outcome counts it as a failure under --upgrade; docs/activity.md says
// `refused` is a check that refused it before anything changed.
func TestReviewOpusUpgradeRefusedLineSaysRefused(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes", "--root", s.root); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	write(t, filepath.Join(filepath.Dir(s.root), "home", setup.RecordFile), "devopsy: v0.1.0\n", 0o600)
	write(t, filepath.Join(host, "docker-down"), "", 0o644)
	out, code := s.run(nil, remote.ServerSetupFlag, "apply", "--upgrade")
	ls := activityLines(t, host)
	if len(ls) == 0 || ls[len(ls)-1].Kind != activity.KindUpgrade || ls[len(ls)-1].Result != activity.ResultRefused {
		t.Errorf("(%d): %+v\n%s", code, ls, out)
	}
	out, code = s.run(nil, remote.ServerSetupFlag, "apply")
	ls = activityLines(t, host)
	if len(ls) == 0 || ls[len(ls)-1].Kind != activity.KindServerSetup || ls[len(ls)-1].Result != activity.ResultRefused {
		t.Errorf("--server-setup's (%d): %+v\n%s", code, ls, out)
	}
}
