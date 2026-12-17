package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/setup"
	"github.com/hanoii/devopsy-cli/internal/update"
	"github.com/hanoii/devopsy-cli/internal/vocab"
)

// runUpgrade handles `devopsy --upgrade [tag]`.
func runUpgrade(args []string) int {
	if len(args) > 1 {
		return usage(nil, cli.UsageError{Flag: "--upgrade " + args[0], Word: args[1]})
	}
	// The tag's shape is the command line's, checked first: whether a build may upgrade is not.
	if len(args) == 1 && !update.IsTag(args[0]) {
		return usage(nil, cli.UsageError{Flag: "--upgrade", Word: args[0], Details: []string{"it takes a release tag, like v0.9.0"}})
	}
	// Its session runs no prelude: on a server, a login the record does not name is refused here,
	// before anything, as every other session's --release-settings refuses it. Only in a
	// session (the server's address it carries): the operator's own --upgrade, with no target,
	// upgrades its own devopsy whatever user it is.
	if s := remote.SessionFrom(os.Getenv); s.Host != "" || s.Server != "" {
		if err := checkDeployUser(deployUserHost(), loginOn(deployUserHost()), asProjectUser, s); err != nil {
			return failErr(err)
		}
	}
	if checkout != "" {
		return fail(checkoutBuild())
	}
	exe, err := os.Executable()
	if err == nil {
		exe, err = filepath.EvalSymlinks(exe)
	}
	if err != nil {
		return failErr(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	tag := ""
	if len(args) == 1 {
		tag = args[0]
		if !strings.HasPrefix(tag, "v") {
			tag = "v" + tag
		}
	} else {
		if tag, err = update.Latest(ctx, update.Repo); err != nil {
			return failErr(err)
		}
		update.Remember(update.CacheFile(), tag)
		if upToDate(tag, version) {
			report.Info(fmt.Sprintf("devopsy %s is the latest release", version))
			return serverApply(exe, version, "")
		}
	}

	tmp, err := update.Prepare(exe)
	if errors.Is(err, fs.ErrPermission) {
		return failErr(&report.Failure{Msg: "cannot write to " + filepath.Dir(exe), Remedies: []report.Remedy{report.Fix("", "sudo devopsy --upgrade")}})
	} else if err != nil {
		return failErr(err)
	}
	report.Info(fmt.Sprintf("downloading devopsy %s", tag))
	bin, err := update.Download(ctx, update.Repo, tag)
	if err == nil {
		err = update.Replace(tmp, exe, bin)
	} else {
		tmp.Close()
		os.Remove(tmp.Name())
	}
	if err != nil {
		return failErr(err)
	}
	v := strings.TrimPrefix(tag, "v")
	if v == version {
		report.Info(fmt.Sprintf("devopsy %s reinstalled (%s)", v, exe))
	} else {
		report.Info(fmt.Sprintf("devopsy changed from %s to %s (%s)", version, v, exe))
	}
	return serverApply(exe, v, version)
}

// checkoutBuild is why a build of a checkout (scripts/devopsy) replaces nothing: --upgrade and
// --match-server-version. Another development build (for example scripts/install-dev's) is
// replaced by the release asked for.
func checkoutBuild() string {
	return fmt.Sprintf("not replacing devopsy %s, which runs from the checkout at %s: check out the version to run there instead", version, checkout)
}

// upToDate reports whether this devopsy, of version, is latest, the latest release's tag, or newer:
// a development build never is, its version naming no release to compare.
func upToDate(latest, version string) bool {
	return update.IsRelease(version) && !update.Newer(latest, version)
}

// runMatchServerVersion implements devopsy @<server> --match-server-version: the server's
// devopsy --version in one session, then --upgrade to that release, older or newer, or
// nothing when it is this one's.
func runMatchServerVersion(t *remote.Target, args []string) int {
	if len(args) > 0 {
		return usage(t, cli.UsageError{Flag: "--match-server-version", Word: args[0]})
	}
	if checkout != "" {
		return fail(checkoutBuild())
	}
	var out bytes.Buffer
	code, err := remote.Call{Target: t, Script: remote.VersionScript(), Stdin: bytes.NewReader(nil), Stdout: &out}.Run(context.Background())
	if err != nil {
		return failErr(err)
	}
	if code != 0 {
		return code
	}
	v, err := serverRelease(out.String())
	if err != nil {
		return failErr(err)
	}
	if v == version {
		report.Info("devopsy " + version + " is the server's already")
		return 0
	}
	if f := belowFloor(t, v); f != nil {
		return failErr(f)
	}
	if says := downgradeSays(version, v); says != "" {
		report.Warn(says)
	}
	return runUpgrade([]string{"v" + v})
}

// belowFloor refuses a match to v, the server's release, below matchFloor, nil for none.
func belowFloor(t *remote.Target, v string) *report.Failure {
	if !update.Newer(matchFloor, v) {
		return nil
	}
	return &report.Failure{Msg: "the server's devopsy " + v + " is older than " + matchFloor + ", the oldest release this devopsy goes back to: nothing downloaded",
		Remedies: []report.Remedy{report.Fix("upgrade the server's devopsy:", remote.UpgradeHint(t))}}
}

// matchFloor is the oldest release --match-server-version goes back to, whatever the server
// answers: one from before a fix on the operator's side (a key's line read as sshd reads it, so
// --ssh-keys add --restricted restricts the key sshd lets in, fixed in 0.93.0) would run against
// the server that chose it. A security fix on the operator's side raises it (AGENTS.md,
// Releasing devopsy).
const matchFloor = "0.93.0"

// downgradeSays is the warning of a match to a server's older release, v, local this devopsy's,
// "" for none: the server's word chooses the release, and an older one may lack a fix of this
// one's.
func downgradeSays(local, v string) string {
	if !update.Newer(local, v) {
		return ""
	}
	return "the server's devopsy " + v + " is older than " + vocab.Operator.Poss + " " + local + ": going back to it, which may lack fixes " + local + " has"
}

// serverRelease is the release a server's devopsy --version names on its first line
// (devopsy 0.69.0), an error for a development build's, which no release matches.
func serverRelease(out string) (string, error) {
	line, _, _ := strings.Cut(out, "\n")
	v, ok := strings.CutPrefix(strings.TrimSpace(line), "devopsy ")
	switch {
	case !ok || v == "":
		return "", errors.New("the server's devopsy answered no version: " + line)
	case !update.IsRelease(v):
		return "", errors.New("the server's devopsy " + v + " is a development build, which no release matches")
	}
	return v, nil
}

// serverApply ends an upgrade: devopsy replaces itself with exe, the binary now in place (of
// version now, from the one it replaced, "" for none), applying the server's setup in upgrade
// mode as upgradeApply says, which asks nothing, restarts nothing and exits 0 whatever fails;
// with no apply, it returns 0.
func serverApply(exe, now, from string) int {
	r, exists, _ := setup.ReadRecord(setup.RecordPath(remote.UserConfigFile()))
	return applyAfterUpgrade(report.Default(), exe, upgradeApply(now, from, r.Version, exists), sessionServer())
}

// applyAfterUpgrade replaces devopsy with exe and args (upgradeApply's), none when nil, saying
// through log, as a warning, why it could not, its fix the setup by server (the session's,
// remote.ServerCommand); it returns 0 either way: the upgrade is done.
func applyAfterUpgrade(log *report.Logger, exe string, args []string, server string) int {
	if args == nil {
		return 0
	}
	// The server's devopsy, its stderr the session's: the session's token, as the upgrade's own.
	err := syscall.Exec(exe, append([]string{exe}, args...), proofEnv(os.Environ()))
	log.SayErr(report.WarnLevel, fmt.Errorf("the server's setup was not applied: %w", err), setupFix(report.Fix, server, "apply it:"))
	return 0
}

// upgradeApply is the apply an upgrade ends with, as exe's arguments, nil for none: a release
// build's, on a server whose record is there (a server is one --server-setup set up, with no
// other sign), once per devopsy version, now the one in place (the new one once replaced)
// against recorded, the record's ("" for none): an up-to-date server applied already is left
// alone, and one whose last apply failed is taken again. A devopsy that replaced another
// (from) names it (--upgraded-from), for the apply's upgrade line.
func upgradeApply(now, from, recorded string, exists bool) []string {
	if !update.IsRelease(now) || !exists || recorded == now {
		return nil
	}
	args := []string{remote.ServerSetupFlag, "apply", "--upgrade"}
	if from != "" && from != now {
		args = append(args, upgradedFrom+from)
	}
	return args
}

// upgradedFrom is the apply's word naming the devopsy an upgrade replaced, its value after it.
const upgradedFrom = "--upgraded-from="

// upgradeCheck is the hidden flag of the background check.
const upgradeCheck = "--upgrade-check"

// runUpgradeCheck records the latest release for updateNotice.
func runUpgradeCheck() int {
	update.Refresh(update.CacheFile(), func() (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		return update.Latest(ctx, update.Repo)
	})
	return 0
}

// updateNotice tells people at a terminal about a newer release, checking at
// most once a day, in the background: a new release shows from the next
// command on. Never in CI, nested devopsy calls (project commands
// calling devopsy) or development builds, and DEVOPSY_NO_UPDATE_CHECK=1 turns
// it off.
func updateNotice() {
	if !update.IsRelease(version) || !term.IsTerminal(int(os.Stderr.Fd())) ||
		os.Getenv("CI") != "" || os.Getenv("DEVOPSY_NO_UPDATE_CHECK") != "" ||
		os.Getenv("DEVOPSY_COMMAND_NAME") != "" {
		return
	}
	file := update.CacheFile()
	latest, stale := update.Cached(file, time.Now())
	if stale {
		// Check in a detached copy of devopsy, so no command ever waits for
		// GitHub: this one replaces itself with docker compose right away.
		// Mark the check first, so concurrent runs start only one.
		update.Remember(file, latest)
		if exe, err := os.Executable(); err == nil {
			cmd := exec.Command(exe, upgradeCheck)
			detach(cmd)
			_ = cmd.Start()
		}
	}
	if !update.Newer(latest, version) {
		return
	}
	cmd := "devopsy --upgrade"
	if exe, err := os.Executable(); err == nil {
		cmd = upgradeCommand(exe)
	}
	report.Say(report.WarnLevel, fmt.Sprintf("devopsy %s is available (this is %s)", strings.TrimPrefix(latest, "v"), version), nil, report.Hint("to upgrade:", cmd))
}

// upgradeCommand is what upgrades the binary at exe: with sudo when its
// directory is someone else's, said before anyone tries. Links are followed,
// as --upgrade does: on servers /usr/local/bin/devopsy links to the deploy
// user's own copy.
func upgradeCommand(exe string) string {
	const writable = 2 // W_OK
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		exe = real
	}
	if syscall.Access(filepath.Dir(exe), writable) != nil {
		return "sudo devopsy --upgrade"
	}
	return "devopsy --upgrade"
}
