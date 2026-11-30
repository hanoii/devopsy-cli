package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/cli"
)

// Review mythos1, round 1 of fix/usage-errors: command lines devopsy cannot run as typed
// that still exit 1, or say another word than the one at fault. Each fails on the branch.
//
// Bug: a usage error the branch's helper does not reach. docs/local.md says exit 2 is "a
// word a flag does not take or lacks, a flag or a word devopsy does not know, an address
// missing; nothing ran", and these are each one of those, refused before any connection.
func TestReviewMythos1UsageErrorsLeftAtOne(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, filepath.Join(s.dot, "commands", "needy"), "#!/bin/sh\n## Needs a target\n## Needs: target\necho ran\n", 0o755)
	write(t, filepath.Join(s.dot, "commands", "here"), "#!/bin/sh\n## Runs here\n## Run: local\necho ran\n", 0o755)
	for _, c := range []struct {
		args []string
		// want is in what it says.
		want string
	}{
		// An address missing: a project command that needs one (cli.CommandRun.Check),
		// as --sync without one, which exits 2.
		{[]string{"needy"}, "needy needs a target"},
		// A word it does not take: an address, for a command that runs without one.
		{[]string{"@prod", "here"}, "takes no address"},
		// A word a flag does not take: --from, as --rollback --from, which exits 2.
		{[]string{"@prod", "--release-no-sync", "--from", "@dev"}, "--release-no-sync"},
		// A word a flag does not take without a target, as --ssh-keys-generate --for
		// without one, which exits 2.
		{[]string{"--import", "app", "--accept-image", "app"}, "--accept-image"},
	} {
		os.Remove(s.sshLog)
		out, code := s.run(nil, c.args...)
		if code != cli.UsageCode || !strings.Contains(out, c.want) || strings.Contains(out, "ran\n") || fileExists(s.sshLog) {
			t.Errorf("%v (%d, want %d):\n%s", c.args, code, cli.UsageCode, out)
		}
	}
}

// Bug: --probe --ip with no value says "--probe takes no --ip", a word it does take: the
// value is what is missing, as --server-setup --root and --ssh-keys-generate --out say
// ("needs <dir>", "needs <file>").
func TestReviewMythos1ProbeIPMissingItsValue(t *testing.T) {
	t.Parallel()
	out, code := runDevopsy(t, t.TempDir(), nil, "--probe", "--ip")
	if code != cli.UsageCode || !strings.HasPrefix(out, "devopsy: error: --probe --ip needs ") {
		t.Errorf("--probe --ip (%d):\n%s", code, out)
	}
	if out, code = runDevopsy(t, t.TempDir(), nil, "--probe", "example.com", "--ip"); code != cli.UsageCode || !strings.HasPrefix(out, "devopsy: error: --probe --ip needs ") {
		t.Errorf("--probe example.com --ip (%d):\n%s", code, out)
	}
}

// Bug (on main too, the same pattern as the one cli.HelpAsked replaced): a -h or --help
// anywhere in a compose command, a word of the program in the container included (past
// --shell's service or its --, exec's or run's command), is taken for compose's own help:
// devopsy runs the command itself with its output captured, in place of the exec (no
// terminal, no stdin, nothing shown until it ends, the start's owners and locks skipped
// for a run), and rewrites "docker compose" to "devopsy" in what the program printed.
// The rule the branch states for devopsy's help (never among the words a flag hands to
// another program) holds for compose's too: only before the command's own words.
func TestReviewMythos1HelpWordOfAProgramIsNotComposeHelp(t *testing.T) {
	t.Parallel()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(tmp, ".devopsy", "compose.yaml"), "services:\n  a:\n    image: busybox\n", 0o644)
	// The fake docker prints its arguments: the program's own are printed as typed only
	// when devopsy execs it.
	for _, args := range [][]string{
		{"exec", "a", "grep", "-h", "docker compose", "notes"},
		{"--shell", "a", "--", "grep", "-h", "docker compose", "notes"},
		{"run", "--rm", "a", "echo", "docker compose", "--help"},
	} {
		out, code := runDevopsy(t, tmp, nil, args...)
		if code != 0 || !strings.Contains(out, "[docker compose]") {
			t.Errorf("%v (%d): the program's words were rewritten, so its output was captured:\n%s", args, code, out)
		}
	}
}
