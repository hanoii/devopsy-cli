package main

import (
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// BUG (review round 3): a snapshot taken of another project, at the same instance and
// environment on the same server, is another target (snapshotSource), and a restore names
// the two with the same words: "snapshot <id> was taken of @vm1:prod, not of @vm1:prod". A
// resolved address holds no project, so where the project alone differs (a project renamed,
// its snapshot imported under the new name; another project's snapshot imported by
// mistake) the line tells nothing apart, in the one case where the code restored is
// another project's.
func TestSnapshotSourceNamesAnotherProjectApart(t *testing.T) {
	t.Parallel()
	place := func(project string) string {
		return "COMPOSE_PROJECT_NAME='" + project + "-prod'\nDEVOPSY_PROJECT='" + project + "'\nDEVOPSY_INSTANCE=''\nDEVOPSY_ENVIRONMENT='prod'\nDEVOPSY_TARGET='vm1:prod'\n"
	}
	source, here, other := snapshotSource(place("shop"), place("store"))
	if !other {
		t.Fatalf("a snapshot of shop's prod in store's prod: taken for the same target")
	}
	if source.says() == here.says() {
		t.Errorf("a snapshot of another project is said to be taken of %s, not of %s: the same words for both", source.says(), here.says())
	}
}

// BUG (review round 3): the address a restore says its snapshot was taken of is the
// DEVOPSY_TARGET of the snapshot's devopsy-target.env as it is, and an imported snapshot's
// file is anyone's: a line break in it starts a row of its own under devopsy's line, which
// reads as devopsy's, a command after "$ " among them, before the restore's question. The
// release's own address is taken only as an address (remote.IsAddress, Session.In), and
// another machine's words stay on the line that says them (report.OnOneLine).
func TestRestoreSaysAnImportedSourceOnOneLine(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	exported, errs, code := s.runIO(nil, nil, "@prod", "--snapshots", "export", m[1])
	if code != 0 {
		t.Fatalf("export (%d):\n%s", code, errs)
	}
	if out, code := s.run(nil, "@solo", "--release"); code != 0 {
		t.Fatalf("solo release (%d):\n%s", code, out)
	}
	_, errs, code = s.runIO(nil, exported, "@solo", "--snapshots", "import")
	im := regexp.MustCompile(`imported snapshot ` + m[1] + ` as ([0-9]{14})`).FindStringSubmatch(errs)
	if code != 0 || im == nil {
		t.Fatalf("import into solo (%d):\n%s", code, errs)
	}
	// What the import's tar could have carried: the import checks nothing of this file.
	file := filepath.Join(s.root, "shop", "solo", "snapshots", im[1], remote.TargetEnvFile)
	const planted = "to fix it, run devopsy @prod --destroy --yes first;"
	text, n := readString(file), 0
	text = regexp.MustCompile(`(?m)^DEVOPSY_TARGET=.*$`).ReplaceAllStringFunc(text, func(string) string {
		n++
		return `DEVOPSY_TARGET="vm9:prod\n` + planted + `"`
	})
	if n != 1 {
		t.Fatalf("the snapshot's %s has no DEVOPSY_TARGET line:\n%s", remote.TargetEnvFile, text)
	}
	write(t, file, text, 0o644)
	out, _ = s.run(nil, "@solo", "--snapshots", "restore", im[1])
	said := false
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, sourceSaid) {
			said = true
		} else if strings.Contains(l, planted) {
			t.Errorf("the snapshot's file starts a row of its own in what the restore says: %q", l)
		}
	}
	if !said {
		t.Errorf("the snapshot's source is not said:\n%s", out)
	}
}

// BUG (review round 3): a full restore refused because its snapshot's config has no place
// for the target ends failed in the server's activity log, where every other refusal of a
// restore before anything changes ends refused (TestActivityCheckRefusesOrFails): the
// refusal is marked one (report.Refused in noPlaceInConfig), and make-release's exit and its
// script's read of it do not carry the mark (failErr, a plain exit 1).
func TestActivityRestoreRefusedForItsSnapshotsConfig(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	exported, errs, code := s.runIO(nil, nil, "@prod", "--snapshots", "export", m[1])
	if code != 0 {
		t.Fatalf("export (%d):\n%s", code, errs)
	}
	// An environment made since, which the snapshot's config does not have.
	conf := filepath.Join(s.dot, "config.yaml")
	write(t, conf, readString(conf)+"  late: {}\n", 0o644)
	if out, code := s.run(nil, "@late", "--release"); code != 0 {
		t.Fatalf("late release (%d):\n%s", code, out)
	}
	_, errs, code = s.runIO(nil, exported, "@late", "--snapshots", "import")
	im := regexp.MustCompile(`imported snapshot ` + m[1] + ` as ([0-9]{14})`).FindStringSubmatch(errs)
	if code != 0 || im == nil {
		t.Fatalf("import into late (%d):\n%s", code, errs)
	}
	before := len(activityLines(t, host))
	out, code = s.run(nil, "@late", "--snapshots", "restore", im[1], "--yes")
	var end *activity.Line
	for _, l := range activityLines(t, host)[before:] {
		if l.Kind == activity.KindRestore && l.Phase == activity.PhaseEnd {
			end = &l
		}
	}
	if code != 1 || !strings.Contains(out, "nothing restored") || end == nil || end.Result != activity.ResultRefused {
		t.Errorf("a restore refused for its snapshot's config (%d): ended as %+v, want %s\n%s", code, end, activity.ResultRefused, out)
	}
}

// BUG (review round 3): with --yes a restore says where its snapshot was taken, and the keys
// that differ, "before anything stops" (docs/snapshots.md, internals/snapshots.md), and it
// says them in its data step, which comes after its snapshot of the data it replaces
// (snapshots: {release: true}) stopped the services: the line that is to keep a restore
// across targets from being a surprise comes once the environment is down.
func TestRestoreSaysItsSourceBeforeItsReleaseSnapshotStops(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.snapshotted("solo", "true", false)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	exported, errs, code := s.runIO(nil, nil, "@prod", "--snapshots", "export", m[1])
	if code != 0 {
		t.Fatalf("export (%d):\n%s", code, errs)
	}
	if out, code := s.run(nil, "@solo", "--release"); code != 0 {
		t.Fatalf("solo release (%d):\n%s", code, out)
	}
	_, errs, code = s.runIO(nil, exported, "@solo", "--snapshots", "import")
	im := regexp.MustCompile(`imported snapshot ` + m[1] + ` as ([0-9]{14})`).FindStringSubmatch(errs)
	if code != 0 || im == nil {
		t.Fatalf("import into solo (%d):\n%s", code, errs)
	}
	out, code = s.run(nil, "@solo", "--snapshots", "restore", im[1], "--yes")
	said, stopped := strings.Index(out, "snapshot "+im[1]+sourceSaid), strings.Index(out, "devopsy: stopping ")
	if code != 0 || said < 0 || stopped < 0 {
		t.Fatalf("a restore with a snapshot of the data it replaces (%d), its source said at %d, its stop at %d:\n%s", code, said, stopped, out)
	}
	if said > stopped {
		t.Errorf("--yes, the snapshot's source said after the services stopped:\n%s", out)
	}
}
