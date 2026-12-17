package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Review round 1 (Opus) of feat/activity-exec: failing tests that prove bugs, kept with a comment
// naming each.

// reviewExecLines are the lines of what devopsy ran (PhaseExec) or read in ls.
func reviewExecLines(ls []activity.Line) []activity.Line {
	var out []activity.Line
	for _, l := range ls {
		if l.Phase == activity.PhaseExec || l.Kind == activity.KindRead {
			out = append(out, l)
		}
	}
	return out
}

// Bug: a compose word pointed at another project by a global flag compose takes before its verb
// in a form composeDid does not read writes a line that names the release's service and carries
// no redirected. Compose 5.5.0 takes a short flag's value attached (`docker compose -pother
// config` names the project "other", `-fother.yaml` reads that file) and its hidden, deprecated
// --workdir (an alias of --project-directory, said deprecated and taken): composeDid reads
// -pother as a flag with no value, and --workdir's value as the verb, so `-- --workdir
// /elsewhere exec app true` reads as an unknown word run on app.
func TestReview1OpusRedirectedByAttachedOrHiddenGlobalFlags(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	anyCompose(t, s)
	for _, args := range [][]string{
		{"--", "-pother", "up", "-d", "app"},
		{"--", "-fother.yaml", "up", "-d", "app"},
		{"--", "--workdir", "/elsewhere", "exec", "app", "true"},
	} {
		before := len(activityLines(t, host))
		out, code := s.run([]string{"FAKE_ANY_COMPOSE=1"}, append([]string{"@prod"}, args...)...)
		if code != 0 {
			t.Errorf("%v (%d):\n%s", args, code, out)
			continue
		}
		ls := reviewExecLines(activityLines(t, host)[before:])
		if len(ls) != 1 || len(ls[0].Redirected) == 0 || ls[0].Service != "" || len(ls[0].Changed) != 0 {
			t.Errorf("%v: a line naming the release's services, not redirected: %+v", args, ls)
		}
	}
}

// Bug: --debug labels on a target prints an imported variable's value as the release holds it
// ("this release imported: ...", debugHost), unmasked, and writes no read: the plan's check of
// --debug's other topics ("makes it a read if one does") missed it. --debug imports prints the
// same of every project on the host (its "release:" and "set by the target:" values).
func TestReview1OpusDebugLabelsPrintsAValueWithNoRead(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	current := filepath.Join(s.root, "shop", "prod", "current")
	write(t, filepath.Join(current, ".devopsy", "compose.yaml"), "services:\n  app:\n    image: x\n    labels:\n      devopsy.import.DB_PASS: db/PASS\n  db:\n    image: y\n", 0o644)
	envFile := remote.ReleaseFile(filepath.Join(current, ".devopsy"), remote.TargetEnvFile)
	write(t, envFile, readString(envFile)+"\n"+remote.ImportedMarker+"\nDB_PASS=s3cret-value\n", 0o600)
	before := len(activityLines(t, host))
	out, err := onServer(s, host, current, nil, "--debug", "labels")
	if err != nil || !strings.Contains(out, "s3cret-value") {
		t.Fatalf("the control, the value printed (%v):\n%s", err, out)
	}
	reads := 0
	for _, l := range activityLines(t, host)[before:] {
		if l.Kind == activity.KindRead {
			reads++
		}
	}
	if reads != 1 {
		t.Errorf("--debug labels printed an imported value and wrote %d reads", reads)
	}
}

// Bug: compose's config with --dry-run prints the resolved config, every value unmasked, as
// without it (checked on compose 5.5.0: `docker compose --dry-run config` and `config --dry-run`
// print the environment's values), but composeDid tests --dry-run before config and returns no
// Did, so the read writes no line: a read hidden by a flag that changes nothing it prints.
func TestReview1OpusDryRunConfigIsARead(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	anyCompose(t, s)
	for _, args := range [][]string{{"config", "--dry-run"}, {"--", "--dry-run", "config"}} {
		before := len(activityLines(t, host))
		out, code := s.run([]string{"FAKE_ANY_COMPOSE=1"}, append([]string{"@prod"}, args...)...)
		if code != 0 {
			t.Errorf("%v (%d):\n%s", args, code, out)
			continue
		}
		ls := reviewExecLines(activityLines(t, host)[before:])
		if len(ls) != 1 || ls[0].Kind != activity.KindRead || ls[0].What != activity.ReadConfig {
			t.Errorf("%v: compose's config printed with no read: %+v", args, ls)
		}
	}
}

// Bug: --shell <word> on a target writes the word typed as the line's service whatever it names,
// where a compose word's services are kept only when the release's compose file has them
// (composeServicesOf): the same filter, written for one of the two.
func TestReview1OpusShellServiceNotTheReleases(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	anyCompose(t, s)
	before := len(activityLines(t, host))
	out, code := s.run([]string{"FAKE_ANY_COMPOSE=1"}, "@prod", "--shell", "notaservice", "--", "true")
	if code != 0 {
		t.Fatalf("--shell (%d):\n%s", code, out)
	}
	ls := reviewExecLines(activityLines(t, host)[before:])
	if len(ls) != 1 || ls[0].Kind != activity.KindShell || ls[0].Service != "" {
		t.Errorf("a word that is no service kept as the shell's: %+v", ls)
	}
}
