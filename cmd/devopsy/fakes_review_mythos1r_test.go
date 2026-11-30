package main

import (
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/report"
)

// Review round 1 (mythos1r), bug: fakeBin's docker refuses a call it does not know with exit
// 64, "which fails the test" (5d1eb12). It fails a test only through devopsy's own exit or
// words, and devopsy takes many a docker failure for an answer: the project users' list below
// passes, as TestProjectUsersListSaysTheDoorCannotServe does, while the fake refused a call it
// made (docker volume ls or network ls by the compose project's label, labelRows), and so does
// TestInstancesEndToEnd's destroy (docker volume ls -q --filter label=..., downIfLeft, where a
// listing that fails reads as something left). Each call the list made is replayed here: none
// may be one the fake refuses.
func TestReviewMythos1rFakeDockerRefusalsReachNoTest(t *testing.T) {
	t.Parallel()
	docker := filepath.Join(fakeBin(t), "docker")
	for name, conf := range map[string]string{
		"no space":            "releases:\n  root: " + t.TempDir() + "\ndoor:\n  users:\n    devopsy-shop: {project: shop}\n",
		"a release root gone": "releases:\n  root: " + filepath.Join(t.TempDir(), "gone") + "\ndoor:\n  space: " + t.TempDir() + "\n  users:\n    devopsy-shop: {project: shop}\n",
	} {
		home := t.TempDir()
		write(t, filepath.Join(home, "config.yaml"), conf, 0o644)
		log := filepath.Join(t.TempDir(), "docker.log")
		out, code := runDevopsy(t, t.TempDir(), []string{"DEVOPSY_HOME=" + home, "PATH=" + fakeBin(t) + ":/usr/bin:/bin", "DOCKER_LOG=" + log}, "--project-users-step", "list")
		if code == 0 || !strings.Contains(out, "devopsy: error: "+report.DoorConfigUnread.Msg()+"\ndevopsy: | ") || !strings.Contains(out, "devopsy-shop  project shop") {
			t.Fatalf("%s: the list (%d):\n%s", name, code, out)
		}
		for _, call := range strings.Split(strings.TrimSpace(readString(log)), "\n") {
			if call == "" {
				continue
			}
			// The fake reads its arguments joined by spaces: split there, they read the same.
			err := exec.Command(docker, strings.Fields(call)...).Run()
			var exit *exec.ExitError
			if errors.As(err, &exit) && exit.ExitCode() == 64 {
				t.Errorf("%s: the list's test passes, and the fake docker refused a call devopsy made in it: docker %s", name, call)
			}
		}
	}
}
