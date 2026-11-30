package main

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Review opus1x, bug: a release whose fetch fails (a pull the registry refuses, a build
// that fails) says no error of devopsy's. not_live without what failed now says the outcome
// as info, on the claim that what failed said its own error above; a fetch's failure is
// compose's lines alone, so the release ends on an info line, cyan, exit 1, with no
// "devopsy: error:" anywhere. The same holds for the other not_live callers that say nothing
// first (the server log's creation, the activating mark's write).
func TestReviewOpus1xFailedPullSaysAnError(t *testing.T) {
	t.Parallel()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	write(t, filepath.Join(bin, "fakessh"), "#!/bin/sh\nfor a; do s=$a; done\nexec sh -c \"$s\"\n", 0o755)
	write(t, filepath.Join(bin, "flock"), "#!/bin/sh\nexit 0\n", 0o755)
	write(t, filepath.Join(bin, "mv"), "#!/bin/sh\nif [ \"$1\" = -Tf ]; then rm -f \"$3\"; exec /bin/mv \"$2\" \"$3\"; fi\nexec /bin/mv \"$@\"\n", 0o755)
	// docker: compose's pull fails as a registry that has no such tag; the rest is fakeBin's.
	fake := fakeBin(t)
	write(t, filepath.Join(bin, "docker"), "#!/bin/sh\ncase \"$*\" in compose*' pull'*) echo 'Error response from daemon: failed to resolve reference \"x:nosuch\": not found' >&2; exit 1 ;; esac\nexec "+filepath.Join(fake, "docker")+" \"$@\"\n", 0o755)
	project := filepath.Join(tmp, "src", "app")
	dot := filepath.Join(project, ".devopsy")
	write(t, filepath.Join(dot, "compose.yaml"), "services:\n  web:\n    image: x\n", 0o644)
	write(t, filepath.Join(dot, "config.yaml"), "project: app\nenvironments:\n prod:\n  mode: image\n  release:\n    run: deploy\n", 0o644)
	write(t, filepath.Join(dot, ".env"), "DEVOPSY_SERVER=devopsy@server\n", 0o644)
	write(t, filepath.Join(dot, "commands", "deploy"), "#!/bin/sh\necho deployed\n", 0o755)
	cmd := exec.Command(binary, "@prod", "--release")
	cmd.Dir = project
	cmd.Env = []string{"DEVOPSY_HOME=" + t.TempDir(), "DEVOPSY_SSH_COMMAND=" + filepath.Join(bin, "fakessh"), "PATH=" + bin + ":" + fake + ":/usr/bin:/bin", "HOME=" + tmp}
	b, _ := cmd.CombinedOutput()
	out := string(b)
	if cmd.ProcessState.ExitCode() == 0 || strings.Contains(out, "deployed") || !strings.Contains(out, "not made current") {
		t.Fatalf("a release whose pull fails (%d):\n%s", cmd.ProcessState.ExitCode(), out)
	}
	if !strings.Contains(out, "devopsy: error: ") {
		t.Errorf("a release whose pull failed exits %d with no error of devopsy's, its last line info:\n%s", cmd.ProcessState.ExitCode(), out)
	}
}
