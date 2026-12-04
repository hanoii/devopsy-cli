package remote

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A project user's docker is the door's client, devopsy itself (image_lock finds it by its file),
// and what it prints when Docker is not answering is Docker's own words, passed through the door
// unproven: the removal's take of the image lock says its own error ("Docker is not answering"),
// as for a deploy user, and only a refusal the door proved is the door's ("the door refused").
//
// Review round 4, a bug: image_lock takes any words the door's client printed for the door's
// refusal (il_door and a non-empty il_said), whatever proves them: Docker's "Cannot connect"
// passed on by the door, or sudo's own refusal, set il_busy to "the door refused", and the take
// says no error of its own, so a --destroy or a --releases remove whose outcome is said as info
// after an error (saidOutcome) says none, and pruning warns that the door refused. Before the
// branch the same words (not devopsy's) said "Docker is not answering".
func TestImageLockDockerDownBehindTheDoor(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("no flock")
	}
	bin, root := t.TempDir(), t.TempDir()
	said := filepath.Join(t.TempDir(), "said")
	// One file as both: a project user's docker is devopsy's binary, links resolved.
	write(t, filepath.Join(bin, "client"), "#!/bin/sh\ncase ${0##*/} in\n"+
		"docker) echo 'Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?' >&2; exit 1 ;;\n"+
		"*) printf '%s\\n' \"$*\" >>"+Quote(said)+" ;;\nesac\n")
	if err := os.Chmod(filepath.Join(bin, "client"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"docker", "devopsy"} {
		if err := os.Symlink(filepath.Join(bin, "client"), filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	target := &Target{Name: "prod", Path: "shop/prod", Project: &Project{Name: "shop"}}
	for _, now := range []string{"", " now"} {
		c := exec.Command("sh", "-c", "set -u\nroot=$R\nimages_dir=$R\ndv_proof=\n"+releaseImages("shop", target)+
			`if image_lock exclusive removing`+now+`; then echo took; else echo "busy $?: $il_busy"; fi
`)
		c.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "R=" + root}
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if strings.Contains(string(out), "the door refused") {
			t.Errorf("image_lock exclusive removing%s took Docker's words through the door for the door's refusal:\n%s", now, out)
		}
		if now == "" && !strings.Contains(readFile(said), "--say error Docker is not answering") {
			t.Errorf("image_lock exclusive removing said no error of its own with Docker down behind the door:\n%s\nsaid:\n%s", out, readFile(said))
		}
	}
}
