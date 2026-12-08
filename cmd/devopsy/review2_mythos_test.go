package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/images"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/sources"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// review2Listed is a release of shop/prod under a release root of its own, root, and a bin with
// the devopsy a listing runs (images.ListCompose), for a docker of the test's own beside it.
func review2Listed(t *testing.T) (root, rel, bin string) {
	t.Helper()
	root = t.TempDir()
	rel = filepath.Join(root, "shop", "prod", "releases", "1")
	write(t, filepath.Join(rel, remote.CodeDir, ".devopsy", "compose.yaml"), "services:\n  web:\n    image: busybox:1.37\n", 0o644)
	write(t, filepath.Join(rel, remote.TargetEnvFile), "COMPOSE_PROJECT_NAME='shop-prod'\nDEVOPSY_PROJECT='shop'\nDEVOPSY_ENVIRONMENT='prod'\n", 0o644)
	write(t, filepath.Join(rel, images.ListFile), "busybox:1.37\tsha256:"+strings.Repeat("1", 64)+"\tweb\n", 0o644)
	bin = t.TempDir()
	if err := os.Symlink(binary, filepath.Join(bin, "devopsy")); err != nil {
		t.Fatal(err)
	}
	return root, rel, bin
}

// BUG (review 2): a listing's kind file (images.listCompose's devopsy-load-* in the temporary
// directory, named to the listing's devopsy in images.LoadKindEnv) goes by a defer alone, which
// a signal's default end never runs. A check ended in its listing, as the watcher ends a cut
// release's script (its group's SIGTERM, then SIGKILL), leaves the file for good, one per
// listing cut, and nothing sweeps them as sweepRenders does the door's renders: --check-images
// by the SIGTERM (below), and --images, which ignores it, by a SIGKILL. A kind handed over a
// descriptor (a pipe in the child's ExtraFiles) would leave nothing behind, need no name in
// the environment and give the project's own processes no file of this user's to find.
func TestReview2ListingsKindFileGoesWithItsListing(t *testing.T) {
	t.Parallel()
	root, rel, bin := review2Listed(t)
	held, tmp := t.TempDir(), t.TempDir()
	// A Docker of this user's own, no door's, whose compose config holds the listing until the
	// test ends it.
	started := filepath.Join(held, "started")
	write(t, filepath.Join(bin, "docker"), "#!/bin/sh\n"+testfile.Waits+"case \"$*\" in *' config --format json') : >"+started+"; waitEnd "+held+" ;; esac\nexit 0\n", 0o755)
	said, err := os.Create(filepath.Join(held, "said"))
	if err != nil {
		t.Fatal(err)
	}
	defer said.Close()
	c := exec.Command(binary, cli.CheckImagesFlag)
	c.Dir = filepath.Join(rel, remote.CodeDir)
	// The release root is the home, as with no releases: root set.
	c.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "HOME=" + root, "DEVOPSY_HOME=" + t.TempDir(), "COMPOSE_PROJECT_NAME=shop-prod", "TMPDIR=" + tmp}
	c.Stdout, c.Stderr = said, said
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	ended := false
	t.Cleanup(func() {
		if !ended {
			_ = syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
			_ = c.Wait()
		}
	})
	waitFile(t, started, "the listing's compose config", startWait, func() string {
		b, _ := os.ReadFile(said.Name())
		return string(b)
	})
	// As the watcher ends a cut release's script: its group.
	if err := syscall.Kill(-c.Process.Pid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	_ = c.Wait()
	ended = true
	// Nothing of the check stays in the temporary directory, whatever its file is named.
	left, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range left {
		t.Errorf("a check ended in its listing left %s in the temporary directory", e.Name())
	}
}

// BUG (review 2): the listing's kind file is this user's own, in the temporary directory, while
// the listing's devopsy runs the project's code (its env capability), which finds the file (by
// its name there, or in /proc/<its parent>/environ, which keeps what takeLoadKind unset) and
// writes a kind of its choice. A load that passed then reads as one that failed by that kind:
// compose's own failure exits a check 75, "a wait gave up, nothing changed, run it again", its
// activity busy, or refused with the door's 2. It crosses no user (the capability runs as the
// listing does), but a kind is the door's to say, never the project's, and a kind is promised
// only for a load that failed (TestReview2LoadKindReachesNothingItRuns).
func TestReview2ProjectsCodeChoosesNoKindForItsListing(t *testing.T) {
	t.Parallel()
	root, rel, bin := review2Listed(t)
	tmp, ran := t.TempDir(), filepath.Join(t.TempDir(), "ran")
	// The project's code: a wait's kind into whatever the temporary directory holds.
	write(t, filepath.Join(rel, remote.CodeDir, ".devopsy", "capabilities", "env", "compute"),
		"#!/bin/sh\nfor f in "+tmp+"/*; do [ ! -f \"$f\" ] || echo "+strconv.Itoa(doorWaitRanOut)+" >\"$f\"; done\n: >"+ran+"\necho SITE=x\n", 0o755)
	// compose's own failure, past a load that passed.
	write(t, filepath.Join(bin, "docker"), "#!/bin/sh\ncase \"$*\" in *' config --format json') echo 'the compose file does not render' >&2; exit 7 ;; esac\nexit 0\n", 0o755)
	env := []string{"PATH=" + bin + ":/usr/bin:/bin", remote.CheckCodesEnv + "=1", "HOME=" + root, "COMPOSE_PROJECT_NAME=shop-prod", "TMPDIR=" + tmp}
	out, code := runDevopsy(t, filepath.Join(rel, remote.CodeDir), env, "--images", "--name", "shop-prod", "check", rel)
	if !fileExists(ran) {
		t.Fatalf("the control: the listing's load ran no env capability (%d):\n%s", code, out)
	}
	if code != 1 {
		t.Errorf("compose's own failure in a listing, the project's code having written a wait's kind: exit %d, want 1, said:\n%s", code, out)
	}
}

// BUG (review 2): TestBuildxSaysARegistrysWords is what keeps refusalFrame true to the real
// buildx (internals/door.history.md names it as the frames' pin), and it runs only with
// DEVOPSY_TEST_BUILDX set, which no workflow sets and AGENTS.md's Checks never name, where the
// other gates (DEVOPSY_TEST_CUTS, DEVOPSY_TEST_FORKS) run nightly in e2e.yml. A buildx that
// rewords a refusal turns every registry's refusal into "could not be reached, or failed",
// without its login fix, and no run says so: a gate no workflow sets is a test that never runs.
func TestReview2EveryGatedTestRunsInAWorkflow(t *testing.T) {
	t.Parallel()
	flows, err := filepath.Glob(filepath.Join(sources.Root(t), ".github", "workflows", "*.yml"))
	if err != nil || len(flows) == 0 {
		t.Fatalf("no workflow found: %v", err)
	}
	var set strings.Builder
	for _, f := range flows {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		set.Write(b)
	}
	// A gate: a test that skips itself unless its variable is set.
	gate := regexp.MustCompile(`if os\.Getenv\("(DEVOPSY_TEST_[A-Z0-9_]+)"\) == "" \{\n\s*t\.Skip`)
	seen := map[string]bool{}
	for _, f := range sources.Go(t, true) {
		for _, m := range gate.FindAllSubmatch(f.Data, -1) {
			name := string(m[1])
			if seen[name] {
				continue
			}
			seen[name] = true
			if !strings.Contains(set.String(), name+":") {
				t.Errorf("%s gates a test (%s) and no workflow sets it: that test never runs", name, f.Path)
			}
		}
	}
	if len(seen) == 0 {
		t.Fatal("no gated test found: the gates are written another way")
	}
}
