package testfile

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Bug (review round 1): GitConfigOff keeps git's global and system config files out, but git
// reads the default core.excludesFile, $XDG_CONFIG_HOME/git/ignore (else
// $HOME/.config/git/ignore), whatever config file it reads: a developer's global ignore (a
// .env, *.log) still changes what a test's git adds and what a release's ls-files and status
// list, which GitEnv(os.Environ()) passes to the tests' git and to NewRecord and Files.
func TestGitEnvKeepsTheDefaultIgnoreOut(t *testing.T) {
	t.Parallel()
	xdg := t.TempDir()
	if err := os.MkdirAll(filepath.Join(xdg, "git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(xdg, "git", "ignore"), []byte("dev.txt\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	if err := os.WriteFile(filepath.Join(repo, "dev.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A developer's environment, as os.Environ() gives it on their machine.
	env := GitEnv(append(os.Environ(), "XDG_CONFIG_HOME="+xdg))
	for _, args := range [][]string{{"init", "-q"}, {"ls-files", "--others", "--exclude-standard"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir, cmd.Env = repo, env
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		if args[0] == "ls-files" && strings.TrimSpace(string(out)) != "dev.txt" {
			t.Errorf("the developer's default ignore applied: untracked %q", out)
		}
	}
}
