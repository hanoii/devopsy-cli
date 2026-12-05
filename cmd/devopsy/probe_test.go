package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// --release-settings prints the server's settings the scripts read, as the config writes them,
// and nothing else of it (gc:'s ages are --gc's own to read), and where this user's image lock
// is (images=): the release root's for the deploy user, the home's for a project user, whose
// release root under releases: root is the deploy user's directory, where it can create nothing.
func TestReleaseSettingsPrints(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	write(t, filepath.Join(home, "config.yaml"), "releases:\n  keep: 3\ngc:\n  containers: 6h\n", 0o600)
	cmd := exec.Command(binary, "--release-settings")
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + home, "DEVOPSY_HOME=" + home}
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"root=" + home + "\n", "keep=3\n"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
	if strings.Contains(string(out), "\ngc_") {
		t.Errorf("gc: printed, which no script reads:\n%s", out)
	}
	root := t.TempDir()
	write(t, filepath.Join(home, "config.yaml"), "releases:\n  root: "+root+"\n", 0o600)
	link := t.TempDir()
	if err := os.Symlink(binary, filepath.Join(link, "docker")); err != nil {
		t.Fatal(err)
	}
	settings := func(path string) string {
		t.Helper()
		cmd := exec.Command(binary, "--release-settings")
		cmd.Env = []string{"PATH=" + path, "HOME=" + home, "DEVOPSY_HOME=" + home}
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	if out := settings(fakeBin(t) + ":/usr/bin:/bin"); !strings.Contains(out, "\nimages="+root+"\n") {
		t.Errorf("the deploy user's image lock not in its release root:\n%s", out)
	}
	if syscall.Access(dockerSocket, 2) == nil {
		t.Skip("this user reaches " + dockerSocket + ": it has no door here")
	}
	if out := settings(link + ":/usr/bin:/bin"); !strings.Contains(out, "root="+root+"\n") || !strings.Contains(out, "\nimages="+home+"\n") {
		t.Errorf("a project user's image lock not in its home:\n%s", out)
	}
}

// A deploy user's config that does not read stops a session's --release-settings with its
// words said and the exit that has the script add no line of its own (no "upgrade it": the
// server's devopsy said why). Its door's own settings (door:) stop only an environment's
// session, whose names they tell from a project user's, by the code its project users are
// refused with, the error its detail; a server's session goes on, and so does a login shell on
// an environment, with that code as a warning: those are where the admin fixes them.
func TestReleaseSettingsSaysWhatDoesNotRead(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	write(t, filepath.Join(home, "config.yaml"), "releases:\n  keep: 3\ndoor:\n  space: /space\n  labels: ['']\n", 0o600)
	settings := func(env []string, args ...string) (string, int) {
		t.Helper()
		cmd := exec.Command(binary, append([]string{"--release-settings"}, args...)...)
		cmd.Env = append([]string{"PATH=/usr/bin:/bin", "HOME=" + home, "DEVOPSY_HOME=" + home}, env...)
		out, err := cmd.CombinedOutput()
		var ee *exec.ExitError
		if err != nil && !errors.As(err, &ee) {
			t.Fatal(err)
		}
		return string(out), cmd.ProcessState.ExitCode()
	}
	unread := report.DoorConfigUnread.Msg() + "\ndevopsy: | "
	if out, code := settings(nil, "shop", "shop-prod"); code != remote.SettingsRefusedExit ||
		!strings.Contains(out, "devopsy: error: "+unread) || !strings.Contains(out, "an empty label") {
		t.Errorf("an environment's session beside a door: that does not read (exit %d):\n%s", code, out)
	}
	if out, code := settings(nil); code != 0 || !strings.Contains(out, "keep=3\n") || strings.Contains(out, "devopsy: ") {
		t.Errorf("a server's session beside a door: that does not read (exit %d):\n%s", code, out)
	}
	if out, code := settings([]string{remote.ShellOpensEnv + "=1"}, "shop", "shop-prod"); code != 0 || !strings.Contains(out, "keep=3\n") ||
		!strings.Contains(out, "devopsy: warning: "+unread) || !strings.Contains(out, "an empty label") {
		t.Errorf("a login shell beside a door: that does not read (exit %d):\n%s", code, out)
	}
	write(t, filepath.Join(home, "config.yaml"), "releases:\n  keep: many\n", 0o600)
	if out, code := settings([]string{remote.ShellOpensEnv + "=1"}); code != remote.SettingsRefusedExit || strings.Contains(out, "W0014") || !strings.Contains(out, "devopsy: error: ") {
		t.Errorf("a releases: that does not read (exit %d):\n%s", code, out)
	}
}

// A project user's --release-settings refuses an environment of another project, naming its
// own, before the script uploads anything; its own project's goes on. Its fix is the address
// as typed with the other project's user (the likely mistake is the address), never renaming
// the checkout to the user's project, which would release this checkout over that project's
// environments; in words when the address names no server.
func TestReleaseSettingsOwnProjectOnly(t *testing.T) {
	t.Parallel()
	typed := remote.Session{Command: "devopsy @devopsy-shop@vm1:prod --status", Host: "devopsy-shop@vm1"}
	if err := ownProjectOnly("devopsy-shop", "shop", typed); err != nil {
		t.Errorf("its own project refused: %v", err)
	}
	if err := ownProjectOnly("deploy", "shop", typed); err != nil {
		t.Errorf("a login named for no project refused: %v", err)
	}
	for _, other := range []string{"blog", "shop-eu"} {
		for _, s := range []remote.Session{typed, {Command: "devopsy @prod --status", Host: "devopsy-shop@vm1"}} {
			err := ownProjectOnly("devopsy-shop", other, s)
			if err == nil {
				t.Fatalf("%s's environment let through", other)
			}
			f, ok := err.(*report.Failure)
			if !ok {
				t.Fatalf("not a failure with its fixes: %v", err)
			}
			lines := f.Msg
			for _, r := range f.Remedies {
				lines += "\n" + r.Text + "\n" + strings.Join(r.Cmds, "\n")
			}
			want := []string{"devopsy-shop works only with project shop's environments, and this checkout's project is " + other, "--project-users add " + other}
			if s == typed {
				want = append(want, "devopsy @devopsy-"+other+"@vm1:prod --status")
			} else {
				want = append(want, "devopsy-"+other+", by its login in the address")
			}
			for _, w := range want {
				if !strings.Contains(lines, w) {
					t.Errorf("no %q in:\n%s", w, lines)
				}
			}
			if strings.Contains(lines, "project: shop") {
				t.Errorf("a fix renames the checkout to shop:\n%s", lines)
			}
		}
	}
}
