package cli

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// BUG (review, mythos3): FindProjectDir reads a .devopsy's owner with os.Stat, which follows a
// link, so a link is judged by what it leads to and its own owner is never read. A link another
// user makes where both write (a shared directory with no sticky bit; any directory on macOS,
// which has no protected_symlinks) to a directory of root's that anyone writes in (/tmp)
// passes as root's, and that user's .env and env capability there run as whoever runs devopsy
// below it. Seen on a throwaway machine: mallory's /srv/shared/.devopsy -> /tmp, and the
// victim's `devopsy --env` in /srv/shared/work ran mallory's /tmp/capabilities/env/compute as
// the victim. git reads the link itself (lstat).
//
// Only root can make a link of another user's, and the search runs as a third: as root on
// Linux in Docker (go test -run TestReviewMythos3ProjectLinkOfAnothers ./internal/cli).
func TestReviewMythos3ProjectLinkOfAnothers(t *testing.T) {
	t.Parallel()
	if dir := os.Getenv("DEVOPSY_TEST_REVIEW_FIND"); dir != "" {
		// The search itself, as the user the test below runs it as.
		found, err := FindProjectDir(dir)
		fmt.Printf("found=%q refused=%v\n", found, ProjectRefused(err))
		return
	}
	if os.Geteuid() != 0 {
		t.Skip("needs root to make a link of another user's")
	}
	const mallory, victim = 61001, 61002
	shared, err := os.MkdirTemp("", "shared")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(shared)
	// A directory of root's that anyone writes in, as /tmp is.
	open := filepath.Join(shared, "tmp")
	work := filepath.Join(shared, "work")
	for dir, mode := range map[string]os.FileMode{shared: 0o755, open: 0o1777, work: 0o755} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, mode); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(shared, ProjectDirName)
	if err := os.Symlink(open, link); err != nil {
		t.Fatal(err)
	}
	if err := os.Lchown(link, mallory, mallory); err != nil {
		t.Fatal(err)
	}
	// The test binary where the victim can run it.
	self, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(shared, "cli.test")
	if err := testfile.Write(bin, self, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "-test.run=^TestReviewMythos3ProjectLinkOfAnothers$", "-test.v")
	cmd.Dir = work
	cmd.Env = []string{"DEVOPSY_TEST_REVIEW_FIND=" + work, "PATH=" + os.Getenv("PATH"), "HOME=" + work, "TMPDIR=" + open}
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: victim, Gid: victim}}
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "found=") {
		t.Fatalf("the search as the victim: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "refused=true") {
		t.Errorf("a .devopsy that is another user's link to root's directory is taken for root's:\n%s", out)
	}
}
