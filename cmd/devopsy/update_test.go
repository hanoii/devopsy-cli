package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/setup"
	"github.com/hanoii/devopsy-cli/internal/testfile"
	"github.com/hanoii/devopsy-cli/internal/update"
)

func TestUpgradeCommand(t *testing.T) {
	t.Parallel()
	if os.Getuid() == 0 {
		t.Skip("root can write everywhere")
	}
	own, other := t.TempDir(), t.TempDir()
	exe := filepath.Join(own, "devopsy")
	if err := os.WriteFile(exe, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(other, "devopsy")
	if err := os.Symlink(exe, link); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(other, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(other, 0o755) })

	// A link in a directory that is not ours to the binary in one that is,
	// as on servers.
	for _, path := range []string{exe, link} {
		if got := upgradeCommand(path); got != "devopsy --upgrade" {
			t.Errorf("upgradeCommand(%s) = %q", path, got)
		}
	}
	if err := os.Chmod(own, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(own, 0o755) })
	if got := upgradeCommand(link); got != "sudo devopsy --upgrade" {
		t.Errorf("upgradeCommand(%s) = %q in a read-only directory", link, got)
	}
}

// Flags that need no project work where the working directory cannot be
// read, like root's for a deploy user.
func TestNoWorkingDirectory(t *testing.T) {
	t.Parallel()
	if os.Getuid() == 0 {
		t.Skip("root can read everywhere")
	}
	dir := filepath.Join(t.TempDir(), "closed")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	run := func(args string) (string, error) {
		cmd := exec.Command("/bin/sh", "-c", `cd "$1" && chmod 000 . && exec "$2" `+args, "sh", dir, binary)
		cmd.Env = []string{"PATH=" + fakeBin(t) + ":/usr/bin:/bin", "HOME=" + t.TempDir()}
		out, err := cmd.CombinedOutput()
		os.Chmod(dir, 0o755)
		return string(out), err
	}
	if out, err := run("ps"); err == nil {
		t.Skipf("the working directory is readable here: %s", out)
	}
	for _, args := range []string{"--version", "--release-settings", "--completion bash"} {
		if out, err := run(args); err != nil {
			t.Errorf("devopsy %s: %v\n%s", args, err, out)
		}
	}
}

// An upgrade applies the server's setup once per devopsy version, the one now in place, from
// a release build, on a server whose record is there: another version's record (or one with
// none) is applied, the same version's left alone, and a laptop, a server never set up and a
// development build apply nothing. A devopsy just replaced is judged by its new version, so a
// server whose record names the one it replaced applies, naming that one for its line.
func TestUpgradeApply(t *testing.T) {
	t.Parallel()
	apply := []string{remote.ServerSetupFlag, "apply", "--upgrade"}
	for _, c := range []struct {
		now, from, recorded string
		exists              bool
		want                []string
	}{
		{"0.65.0", "", "0.64.0", true, apply},
		{"0.65.0", "", "", true, apply},
		{"0.65.0", "", "0.65.0", true, nil},
		{"0.65.0", "", "", false, nil},
		{"dev", "", "0.64.0", true, nil},
		{"0.65.0", "0.64.0", "0.64.0", true, append(slices.Clone(apply), "--upgraded-from=0.64.0")},
		{"0.65.0", "0.65.0", "0.64.0", true, apply},
	} {
		if got := upgradeApply(c.now, c.from, c.recorded, c.exists); !slices.Equal(got, c.want) {
			t.Errorf("%s from %q, recorded %q, there %v: %q", c.now, c.from, c.recorded, c.exists, got)
		}
	}
}

// An upgrade whose apply cannot start (its binary gone, say) warns, offering --server-setup by
// the session's server, by its placeholder without one, and exits 0: the upgrade itself is done.
func TestApplyAfterUpgradeFails(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	for server, fix := range map[string]string{
		"devopsy@vm1:": "devopsy: | apply it:\ndevopsy: | $ devopsy @devopsy@vm1: --server-setup\n",
		"":             "devopsy: | apply it, with the server's address in place of {server}:\ndevopsy: | $ devopsy @{server}: --server-setup\n",
	} {
		out.Reset()
		if code := applyAfterUpgrade(report.New(&out, false, 0), filepath.Join(t.TempDir(), "gone"), []string{remote.ServerSetupFlag, "apply", "--upgrade"}, server); code != 0 ||
			!strings.Contains(out.String(), "devopsy: warning: the server's setup was not applied: ") || !strings.Contains(out.String(), fix) {
			t.Errorf("server %q (%d):\n%s", server, code, out.String())
		}
	}
	out.Reset()
	if code := applyAfterUpgrade(report.New(&out, false, 0), "/nonexistent", nil, ""); code != 0 || out.Len() != 0 {
		t.Errorf("not set up (%d):\n%s", code, out.String())
	}
}

// The apply an upgrade ends with is the server's devopsy's own, its stderr the session's: it gets
// the session's token, so its lines arrive proven as the upgrade's did.
func TestApplyAfterUpgradeProves(t *testing.T) {
	t.Parallel()
	exe := filepath.Join(t.TempDir(), "devopsy")
	if err := testfile.Write(exe, []byte("#!/bin/sh\nprintf '%s' \"${"+remote.ProofEnv+"-none}\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	c := exec.Command(os.Args[0])
	c.Env = append(os.Environ(), "DEVOPSY_TEST_APPLY="+exe)
	out, err := c.Output()
	if err != nil || string(out) != proofToken {
		t.Errorf("the apply was exec'd with the token %q (%v), want the session's", out, err)
	}
}

// --match-server-version reads the server's devopsy --version in one session: a server of this
// devopsy's version downloads nothing, a server's development build is refused, and so is a
// checkout's build, before connecting.
func TestMatchServerVersion(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	match := func(exe string) (string, int) {
		cmd := exec.Command(exe, "@prod", "--match-server-version")
		cmd.Dir, cmd.Env = s.project, s.env
		out, _ := cmd.CombinedOutput()
		return string(out), cmd.ProcessState.ExitCode()
	}
	rel, err := releaseBinary()
	if err != nil {
		t.Fatal(err)
	}
	s.logs()
	if out, code := match(binary); code != 1 || !strings.Contains(out, "runs from the checkout at") {
		t.Errorf("a local development build (%d):\n%s", code, out)
	}
	if _, ssh := s.logs(); ssh != "" {
		t.Errorf("a local development build connected:\n%s", ssh)
	}
	if out, code := match(rel); code == 0 || !strings.Contains(out, "devopsy: error: the server's devopsy dev is a development build, which no release matches\n") {
		t.Errorf("the server's development build (%d):\n%s", code, out)
	}
	asRelease(t, s)
	if out, code := match(rel); code != 0 || out != "devopsy: devopsy "+releaseVersion+" is the server's already\n" {
		t.Errorf("the server's version already (%d):\n%s", code, out)
	}
}

// A match to an older release than this devopsy's says so, both versions named: the server's
// answer chooses the release, and a hostile one would pick one from before a fix.
func TestMatchServerVersionSaysADowngrade(t *testing.T) {
	t.Parallel()
	for local, v := range map[string]string{"0.60.0": "0.59.9", "1.2.0": "0.99.0"} {
		if got := downgradeSays(local, v); !strings.Contains(got, v) || !strings.Contains(got, local) {
			t.Errorf("%s to %s: %q", local, v, got)
		}
	}
	for local, v := range map[string]string{"0.59.9": "0.60.0", "0.60.0": "0.60.0"} {
		if got := downgradeSays(local, v); got != "" {
			t.Errorf("%s to %s: %q", local, v, got)
		}
	}
}

// --match-server-version refuses a server's release below its floor, offering the server's
// --upgrade, and the floor is a release this build can be: at or below the next minor after
// the newest tag, the release this branch will be at most (no tags to read, nothing to check),
// so a floor set too high never refuses every server.
func TestMatchFloorIsReleased(t *testing.T) {
	t.Parallel()
	tg := &remote.Target{Host: "vm1"}
	if f := belowFloor(tg, "0.82.9"); f == nil || !strings.Contains(strings.Join(f.Remedies[0].Cmds, " "), "--upgrade") {
		t.Errorf("a server below the floor: %v", f)
	}
	if f := belowFloor(tg, matchFloor); f != nil {
		t.Errorf("a server at the floor: %v", f)
	}
	if !update.IsRelease(matchFloor) {
		t.Fatalf("the floor %q is no release", matchFloor)
	}
	out, err := exec.Command("git", "describe", "--tags", "--abbrev=0", "--match", "v*").Output()
	if err != nil {
		t.Skip("no tag to read")
	}
	tag := strings.TrimPrefix(strings.TrimSpace(string(out)), "v")
	parts := strings.Split(tag, ".")
	if len(parts) != 3 {
		t.Fatalf("the newest tag %q", tag)
	}
	minor, _ := strconv.Atoi(parts[1])
	next := parts[0] + "." + strconv.Itoa(minor+1) + ".0"
	if update.Newer(matchFloor, next) {
		t.Errorf("the floor %s is above %s, the next release after %s", matchFloor, next, tag)
	}
}

// The server's devopsy --version names its release on its first line, and anything else names
// none: no download is tried.
func TestServerRelease(t *testing.T) {
	t.Parallel()
	for out, want := range map[string]string{
		"devopsy 0.69.0\ndocker 29.9.1\ndocker compose 5.5.0\n": "0.69.0",
		"devopsy v0.69.0-2-g1a2b3c4-dirty\n":                    "is a development build",
		"devopsy dev\n":                                         "is a development build",
		"":                                                      "answered no version",
		"sh: 1: devopsy: not found\n":                           "answered no version",
	} {
		got, err := serverRelease(out)
		if err != nil {
			got = err.Error()
		}
		if !strings.Contains(got, want) {
			t.Errorf("%q: %q, want %q", out, got, want)
		}
	}
}

// --upgrade's session runs no prelude: on a server whose record names another user, it refuses
// the login itself, W0009, before anything (no release asked of GitHub, no binary replaced).
func TestUpgradeRefusesAnotherLogin(t *testing.T) {
	t.Parallel()
	if os.Getuid() == 0 {
		t.Skip("root is never checked")
	}
	host := t.TempDir()
	write(t, filepath.Join(host, setup.DeployUserFile), setup.DeployUserText("someone-else"), 0o644)
	cmd := exec.Command(binary, "--upgrade")
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + t.TempDir(), remote.HostRootEnv + "=" + host, remote.HostEnv + "=vm1"}
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "error: "+report.NotDeployUser.Msg()) || !strings.Contains(string(out), "$ devopsy @someone-else@vm1: --server-info") {
		t.Errorf("another login's --upgrade (%v):\n%s", err, out)
	}
}

// --upgrade without a target upgrades this devopsy, the operator's: run outside any session
// (none of a session's variables) on a machine whose record names another deploy user, it is
// never refused as a login that is not that user, as no other command run there is.

func TestUpgradeOutsideASessionChecksNoLogin(t *testing.T) {
	t.Parallel()
	if os.Getuid() == 0 {
		t.Skip("root is never checked")
	}
	host := t.TempDir()
	write(t, filepath.Join(host, setup.DeployUserFile), setup.DeployUserText("someone-else"), 0o644)
	cmd := exec.Command(binary, "--upgrade")
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + t.TempDir(), remote.HostRootEnv + "=" + host}
	out, _ := cmd.CombinedOutput()
	if strings.Contains(string(out), report.NotDeployUser.Msg()) {
		t.Errorf("the operator's own --upgrade refused as a login that is not the deploy user:\n%s", out)
	}
}

// A development build is never up to date, whatever its version says: an installed one
// (scripts/install-dev's) upgrades to the latest release, as a release older than it does.
func TestUpToDate(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		version string
		want    bool
	}{
		{"0.9.0", true},
		{"0.9.1", true},
		{"0.8.9", false},
		{"v0.9.0-2-g1a2b3c4-dirty", false},
		{"v0.9.0", false},
		{"dev", false},
	} {
		if got := upToDate("v0.9.0", c.version); got != c.want {
			t.Errorf("upToDate(v0.9.0, %s) = %v, want %v", c.version, got, c.want)
		}
	}
}
