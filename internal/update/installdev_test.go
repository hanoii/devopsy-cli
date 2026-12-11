package update

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/sources"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// scripts/install-dev builds the checkout over the devopsy in PATH, or the file named, through a
// link to the file it names, unmarked as a checkout's build (so --upgrade takes it back to a
// release); it refuses, changing nothing, a target that is the checkout's own devopsy-dev, a
// directory it cannot write to, and no devopsy to find.
func TestInstallDev(t *testing.T) {
	t.Parallel()
	script, err := os.ReadFile(filepath.Join(sources.Root(t), "scripts", "install-dev"))
	if err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := testfile.Write(filepath.Join(repo, "scripts", "install-dev"), script, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := testfile.Write(filepath.Join(repo, "scripts", "devopsy"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// go build writes its ldflags as the binary.
	fakes := t.TempDir()
	goFake := `#!/bin/sh
while [ $# -gt 0 ]; do
	case $1 in
	-ldflags) flags=$2; shift ;;
	-o) out=$2; shift ;;
	esac
	shift
done
printf '%s\n' "$flags" > "$out"
`
	if err := testfile.Write(filepath.Join(fakes, "go"), []byte(goFake), 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(path string, args ...string) int {
		t.Helper()
		cmd := exec.Command(filepath.Join(repo, "scripts", "install-dev"), args...)
		cmd.Env = []string{"HOME=" + t.TempDir(), "PATH=" + fakes + ":" + path + ":/usr/bin:/bin"}
		out, _ := cmd.CombinedOutput()
		t.Logf("install-dev %s:\n%s", strings.Join(args, " "), out)
		return cmd.ProcessState.ExitCode()
	}
	read := func(file string) string {
		data, _ := os.ReadFile(file)
		return string(data)
	}

	// The devopsy in PATH, a link to the file it replaces, the link kept.
	real, onPath := t.TempDir(), t.TempDir()
	file := filepath.Join(real, "devopsy")
	if err := testfile.Write(file, []byte("release\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(file, filepath.Join(onPath, "devopsy")); err != nil {
		t.Fatal(err)
	}
	if code := run(onPath); code != 0 || !strings.Contains(read(file), "main.version=") || strings.Contains(read(file), "main.checkout") {
		t.Errorf("over the devopsy in PATH (%d): %q", code, read(file))
	}
	if fi, err := os.Lstat(filepath.Join(onPath, "devopsy")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the link in PATH was replaced: %v", err)
	}

	// A file named, not there yet.
	named := filepath.Join(t.TempDir(), "devopsy")
	if code := run(t.TempDir(), named); code != 0 || !strings.Contains(read(named), "main.version=") {
		t.Errorf("over a file named (%d): %q", code, read(named))
	}

	// The checkout's devopsy-dev linked as devopsy: its wrapper stays.
	wrapper := t.TempDir()
	if err := os.Symlink(filepath.Join(repo, "scripts", "devopsy"), filepath.Join(wrapper, "devopsy")); err != nil {
		t.Fatal(err)
	}
	if code := run(wrapper); code != 1 || read(filepath.Join(repo, "scripts", "devopsy")) != "#!/bin/sh\n" {
		t.Errorf("over the checkout's devopsy-dev (%d)", code)
	}

	// No devopsy to find.
	if code := run(t.TempDir()); code != 1 {
		t.Errorf("no devopsy in PATH (%d)", code)
	}

	if os.Getuid() == 0 {
		return // root writes everywhere
	}
	locked := t.TempDir()
	if err := testfile.Write(filepath.Join(locked, "devopsy"), []byte("release\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o755) })
	if code := run(locked); code != 1 || read(filepath.Join(locked, "devopsy")) != "release\n" {
		t.Errorf("a directory it cannot write to (%d)", code)
	}
}
