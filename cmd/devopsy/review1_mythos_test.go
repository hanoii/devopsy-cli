package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Review round 1 (Mythos), bug: a typed word writes no line in an environment whose directory,
// or its project's, was moved to another disk and linked back, a layout the server's listing
// takes as an environment (envDirs). releasePlace reads the release's real path, and envPathOf
// takes a base only under the release root or the root's own real path: a link below the root
// leaves the base outside both, and every exec line, read and destroy-in-place there is dropped
// in silence, while the environment's releases and syncs still write theirs.
func TestReview1ExecLineInALinkedEnvironment(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	anyCompose(t, s)
	release := strings.TrimPrefix(s.current("prod"), "releases/")
	// The control: the environment in place writes its line.
	before := len(activityLines(t, host))
	if out, code := s.run([]string{"FAKE_ANY_COMPOSE=1"}, "@prod", "up", "-d"); code != 0 {
		t.Fatalf("up in place (%d):\n%s", code, out)
	}
	if got := execSummary(t, activityLines(t, host)[before:], "shop/prod", release); len(got) != 1 {
		t.Fatalf("the control, in place: %q", got)
	}
	// The project's directory on another disk, linked back.
	disk := filepath.Join(filepath.Dir(s.root), "disk")
	if err := os.Mkdir(disk, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(s.root, "shop"), filepath.Join(disk, "shop")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(disk, "shop"), filepath.Join(s.root, "shop")); err != nil {
		t.Fatal(err)
	}
	before = len(activityLines(t, host))
	if out, code := s.run([]string{"FAKE_ANY_COMPOSE=1"}, "@prod", "up", "-d"); code != 0 {
		t.Fatalf("up through the link (%d):\n%s", code, out)
	}
	if got := execSummary(t, activityLines(t, host)[before:], "shop/prod", release); len(got) != 1 || got[0] != "compose up -" {
		t.Errorf("a typed up in an environment linked from another disk wrote %q, want its one line", got)
	}
}

// Review round 1 (Mythos), bug: `exec <service> <command> --dry-run` writes no line, though the
// command runs in the container. Compose stops reading its own flags at exec's service, as at
// run's (Compose 5.5.0: `docker compose exec app echo ran --dry-run` prints "ran --dry-run"),
// and dryRun stops there for run alone: a tool's own --dry-run (a migration's, a sync's) reads
// as compose's, composeDid returns nothing, and the access is never written.
func TestReview1ExecWithItsCommandsDryRunFlag(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	anyCompose(t, s)
	release := strings.TrimPrefix(s.current("prod"), "releases/")
	for _, c := range []struct {
		args []string
		want string
	}{
		// The control: the same word with no such flag, on another service (exec is counted).
		{[]string{"exec", "db", "tool"}, "compose exec db"},
		{[]string{"exec", "app", "tool", "--dry-run"}, "compose exec app"},
	} {
		before := len(activityLines(t, host))
		if out, code := s.run([]string{"FAKE_ANY_COMPOSE=1"}, append([]string{"@prod"}, c.args...)...); code != 0 {
			t.Errorf("%v (%d):\n%s", c.args, code, out)
			continue
		}
		if got := strings.Join(execSummary(t, activityLines(t, host)[before:], "shop/prod", release), "\n"); got != c.want {
			t.Errorf("%v: %q, want %q", c.args, got, c.want)
		}
	}
}

// Review round 1 (Mythos), bug: a compose word's verb is kept only where the cache of compose's
// commands has it, and that cache is written only when a plain word is typed (typed's check):
// where none was yet (the hatch and a word after a flag go past the check), `-- exec app true`
// is written with no verb, so it is no counted line either (the compose key reads the verb):
// every call writes a line in full, the flood the counter is there to stop, each saying only
// "a compose command ran". What a line says and whether it is counted follow from what was
// typed before it.
func TestReview1HatchExecWithNoCacheIsCounted(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	anyCompose(t, s)
	release := strings.TrimPrefix(s.current("prod"), "releases/")
	before := len(activityLines(t, host))
	for range 3 {
		if out, code := s.run([]string{"FAKE_ANY_COMPOSE=1"}, "@prod", "--", "exec", "app", "true"); code != 0 {
			t.Fatalf("-- exec (%d):\n%s", code, out)
		}
	}
	if got := strings.Join(execSummary(t, activityLines(t, host)[before:], "shop/prod", release), "\n"); got != "compose exec app" {
		t.Errorf("three `-- exec app true` on a server that never cached compose's commands wrote:\n%s\nwant one line, compose exec app, the rest counted", got)
	}
}

// Review round 1 (Mythos), bug: compose's flags before its verb are read by a table and a form
// that miss what compose takes (Compose 5.5.0). A short flag with its value attached (-pother,
// -fother.yaml) is read as a flag with no value: the command runs on another project or file,
// and the line names this release's services with no redirected. A value flag the table lacks
// (--workdir, the old name of --project-directory, which compose still takes) leaves its value
// read as the verb: with a word that only reads there (ps), no line is written for the up that
// ran.
func TestReview1ComposeFlagsBeforeTheVerb(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	anyCompose(t, s)
	release := strings.TrimPrefix(s.current("prod"), "releases/")
	// A plain word first, so that the verbs below are kept (the cache, the bug of the test
	// above).
	if out, code := s.run([]string{"FAKE_ANY_COMPOSE=1"}, "@prod", "up", "-d"); code != 0 {
		t.Fatalf("up (%d):\n%s", code, out)
	}
	for _, c := range [][]string{
		// The control, the flag and its value apart.
		{"--", "-p", "other", "up", "app"},
		{"--", "-pother", "up", "app"},
		{"--", "-fother.yaml", "up", "app"},
		{"--", "--workdir", "ps", "up", "app"},
	} {
		before := len(activityLines(t, host))
		if out, code := s.run([]string{"FAKE_ANY_COMPOSE=1"}, append([]string{"@prod"}, c...)...); code != 0 {
			t.Errorf("%v (%d):\n%s", c, code, out)
			continue
		}
		if got := execSummary(t, activityLines(t, host)[before:], "shop/prod", release); len(got) != 1 || !strings.HasPrefix(got[0], "compose up - redirected=") {
			t.Errorf("%v: %q, want one line of an up that names no service and says redirected", c, got)
		}
	}
}

// Review round 1 (Mythos), bug: composeFlags reads compose's global value flags after the verb
// as compose's own, with a value, on the premise that compose takes them there. Compose 5.5.0
// takes none: `up -f x`, `ps -p x`, `config --profile x` and every other global value flag after
// a verb are refused as unknown, --dry-run alone being taken there, and the few it takes are the
// verb's own (rm -f, run -p, build --progress, and --parallel, a flag of pull's and build's with
// no value). So a redirected read after the verb is only ever of a command compose refused, and
// where a verb's own flag has a global's name its next word is dropped as a value: pull's
// service here.
func TestReview1VerbsOwnFlagWithAGlobalsName(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	anyCompose(t, s)
	release := strings.TrimPrefix(s.current("prod"), "releases/")
	for _, c := range [][]string{
		// The control, with no flag.
		{"pull", "app"},
		{"pull", "--parallel", "app"},
	} {
		before := len(activityLines(t, host))
		if out, code := s.run([]string{"FAKE_ANY_COMPOSE=1"}, append([]string{"@prod"}, c...)...); code != 0 {
			t.Errorf("%v (%d):\n%s", c, code, out)
			continue
		}
		if got := strings.Join(execSummary(t, activityLines(t, host)[before:], "shop/prod", release), "\n"); got != "compose pull app" {
			t.Errorf("%v: %q, want %q", c, got, "compose pull app")
		}
	}
}
