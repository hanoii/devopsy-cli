package main

import (
	"errors"
	"io"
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
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// --images' usage names every word runImages takes (review round 4: it
// left out hold).
func TestImagesUsageNamesEveryWord(t *testing.T) {
	t.Parallel()
	src, err := os.ReadFile("images.go")
	if err != nil {
		t.Fatal(err)
	}
	body := string(src)
	i := strings.Index(body, "switch words[0] {")
	if i < 0 {
		t.Fatal("no switch over the words in images.go")
	}
	body = body[i:]
	body = body[:strings.Index(body, "\n\t}\n")]
	cmd := exec.Command(binary, "--images")
	out, _ := cmd.CombinedOutput()
	usage := regexp.MustCompile(`--name <compose name> (\S+)`).FindStringSubmatch(string(out))
	if usage == nil {
		t.Fatalf("no usage:\n%s", out)
	}
	have := map[string]bool{}
	for _, w := range strings.Split(usage[1], "|") {
		have[w] = true
	}
	for _, m := range regexp.MustCompile(`(?m)^\tcase "([a-z-]+)":`).FindAllStringSubmatch(body, -1) {
		if !have[m[1]] {
			t.Errorf("the usage leaves out %s: %s", m[1], usage[1])
		}
	}
}

// listedRelease is a release of shop/prod under a release root of its own, root, and a bin with
// the devopsy a listing runs (images.ListCompose), for a docker of the test's own beside it.
func listedRelease(t *testing.T) (root, rel, bin string) {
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

// A listing's devopsy tells its load's kind on the pipe the listing hands it
// (images.LoadKindEnv) and on nothing else: neither the variable nor the descriptor reaches what
// it runs, the env capability (the project's code) or compose, so nothing it runs tells a kind;
// and it tells one only for a load that failed, never for compose's own failure past a load that
// passed, whose exit stays compose's.
func TestListingsLoadKindReachesNothingItRuns(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	project := filepath.Join(dir, "project")
	// What each saw: the variable, and whether the descriptor is open.
	saw := func(name string) string {
		return `echo "${` + images.LoadKindEnv + `:-}" >` + dir + `/` + name + `
if (true >&3) 2>/dev/null; then echo open >>` + dir + `/` + name + `; fi
`
	}
	write(t, filepath.Join(project, ".devopsy", "compose.yaml"), "services: {}\n", 0o644)
	write(t, filepath.Join(project, ".devopsy", "capabilities", "env", "compute"), "#!/bin/sh\n"+saw("capability")+"[ ! -f "+dir+"/fail ] || exit 1\necho SITE=x\n", 0o755)
	bin := filepath.Join(dir, "bin")
	write(t, filepath.Join(bin, "docker"), "#!/bin/sh\n"+saw("compose")+"exit 7\n", 0o755)
	list := func() (string, int, string) {
		kind, tell, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer kind.Close()
		cmd := exec.Command(binary, "--", "config")
		cmd.Dir = project
		cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "HOME=" + t.TempDir(), "DEVOPSY_HOME=" + t.TempDir(), images.LoadKindEnv + "=3"}
		cmd.ExtraFiles = []*os.File{tell}
		out, err := cmd.CombinedOutput()
		tell.Close()
		var ee *exec.ExitError
		if err != nil && !errors.As(err, &ee) {
			t.Fatal(err)
		}
		told, _ := io.ReadAll(kind)
		return string(out), cmd.ProcessState.ExitCode(), string(told)
	}
	if out, code, told := list(); code != 7 || told != "" {
		t.Errorf("compose failing past a load that passed: exit %d (want compose's 7), the kind told %q, said:\n%s", code, told, out)
	}
	for _, what := range []string{"capability", "compose"} {
		if got := readString(filepath.Join(dir, what)); got != "\n" {
			t.Errorf("the %s got the variable or the descriptor: %q", what, got)
		}
	}
	// A load that fails (the env capability's) tells its kind: what kept it from telling.
	write(t, filepath.Join(dir, "fail"), "", 0o644)
	if out, code, told := list(); code != 1 || told != strconv.Itoa(doorCouldNotTell) {
		t.Errorf("a load that failed: exit %d, the kind told %q, said:\n%s", code, told, out)
	}
}

// A check ended in its listing, as the watcher ends a cut release's script (its group's SIGTERM),
// leaves nothing of the listing in the temporary directory: the kind goes over a pipe, which
// ends with its processes.
func TestListingCutLeavesNothing(t *testing.T) {
	t.Parallel()
	root, rel, bin := listedRelease(t)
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
	if err := syscall.Kill(-c.Process.Pid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	_ = c.Wait()
	ended = true
	left, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range left {
		t.Errorf("a check ended in its listing left %s in the temporary directory", e.Name())
	}
}

// The project's code a listing's load runs (its env capability) tells no kind for it, by the
// descriptor or by any file of this user's: compose's own failure past a load that passed exits
// a check 1, never a kind the project chose (a wait's 75, a refusal's).
func TestProjectsCodeTellsNoKindForItsListing(t *testing.T) {
	t.Parallel()
	root, rel, bin := listedRelease(t)
	tmp, ran := t.TempDir(), filepath.Join(t.TempDir(), "ran")
	wait := strconv.Itoa(doorWaitRanOut)
	write(t, filepath.Join(rel, remote.CodeDir, ".devopsy", "capabilities", "env", "compute"),
		"#!/bin/sh\nfor f in "+tmp+"/*; do [ ! -f \"$f\" ] || echo "+wait+" >\"$f\"; done\n(echo "+wait+" >&3) 2>/dev/null\n: >"+ran+"\necho SITE=x\n", 0o755)
	// compose's own failure, past a load that passed.
	write(t, filepath.Join(bin, "docker"), "#!/bin/sh\ncase \"$*\" in *' config --format json') echo 'the compose file does not render' >&2; exit 7 ;; esac\nexit 0\n", 0o755)
	env := []string{"PATH=" + bin + ":/usr/bin:/bin", remote.CheckCodesEnv + "=1", "HOME=" + root, "COMPOSE_PROJECT_NAME=shop-prod", "TMPDIR=" + tmp}
	out, code := runDevopsy(t, filepath.Join(rel, remote.CodeDir), env, "--images", "--name", "shop-prod", "check", rel)
	if !fileExists(ran) {
		t.Fatalf("the control: the listing's load ran no env capability (%d):\n%s", code, out)
	}
	if code != 1 {
		t.Errorf("compose's own failure in a listing, the project's code having told a wait's kind: exit %d, want 1, said:\n%s", code, out)
	}
}
