package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/probe"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// runProbe implements `devopsy --probe [--ip <server ip>] <host>...`: DNS,
// the certificate and HTTPS of each host, checked from the operator's machine.
// Exits 1 when any host has a problem, so it works as a smoke test.
func runProbe(args []string) int {
	ip := ""
	var hosts []string
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--ip" && valueMissing(args, i):
			return usage(nil, cli.UsageError{Flag: "--probe --ip", Needs: "<server ip>"})
		case a == "--ip":
			ip = args[i+1]
			i++
		case strings.HasPrefix(a, "--ip="):
			ip = strings.TrimPrefix(a, "--ip=")
		case strings.HasPrefix(a, "-"):
			return usage(nil, cli.UsageError{Flag: "--probe", Word: a})
		default:
			hosts = append(hosts, strings.ToLower(a))
		}
	}
	switch {
	case ip != "" && net.ParseIP(ip) == nil:
		return usage(nil, cli.UsageError{Flag: "--probe --ip", Word: ip, Details: []string{"--ip takes the server's IP address"}})
	case len(hosts) == 0:
		return usage(nil, cli.UsageError{Flag: "--probe", Needs: "<host>..."})
	}
	if ip != "" {
		ip = net.ParseIP(ip).String()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	checker := probe.Public(ctx)
	var reports []probe.Report
	ok := true
	for _, h := range hosts {
		r := probe.Host(ctx, checker, ip, h)
		ok = ok && r.OK()
		reports = append(reports, r)
	}
	fmt.Print(probe.Format(reports))
	if !ok {
		return 1
	}
	return 0
}

// runPrepareRelease implements the hidden --prepare-release, run by the
// release script on the server (cli.PrepareRelease): on stdout, the role
// the release takes, which its script notes once it is current.
func runPrepareRelease(cwd string, args []string) int {
	reload := len(args) == 1 && args[0] == "reload"
	if len(args) > 0 && !reload {
		return usage(nil, cli.WordsError(cli.PrepareReleaseFlag, args, "[reload]"))
	}
	cli.Progress = func(s string) { report.Info(s) }
	said, taken, err := cli.PrepareRelease(cwd, os.Environ(), reload)
	for _, s := range said {
		report.Info(s)
	}
	if err != nil {
		return failCheck(err)
	}
	if taken != "" {
		// The result: the role it takes, which nothing running held, noted at its switch.
		fmt.Println(taken)
	}
	return 0
}

// runReleaseSettings implements the hidden --release-settings [<project> <compose name>],
// run first by every script on a server: the machine's releases: and snapshots: settings
// and the features it has (remote.FeaturesList), as key=value lines. Given an environment's
// project and compose name, it refuses the deploy user one whose name is a project user's
// (doorNameOwner), or that of a project sharing compose names with a project user's
// (doorProjectClash), or any while the door's settings do not read but for a login shell
// (remote.ShellOpensEnv), which it warns, before the script
// changes anything, with remote.SettingsRefusedExit: compose acts on a project by its name
// alone, so a --destroy there takes that user's containers and volumes down. Before anything,
// it refuses a login that is not the server's deploy user (checkDeployUser) the same way.
func runReleaseSettings(args []string) int {
	if len(args) != 0 && len(args) != 2 {
		return usage(nil, cli.WordsError("--release-settings", args, "<project>", "<compose name>"))
	}
	if err := checkDeployUser(deployUserHost(), loginOn(deployUserHost()), asProjectUser, remote.SessionFrom(os.Getenv)); err != nil {
		failErr(err)
		return remote.SettingsRefusedExit
	}
	if len(args) == 2 && asProjectUser() {
		if err := ownProjectOnly(currentLogin().name, args[0], remote.SessionFrom(os.Getenv)); err != nil {
			failErr(err)
			return remote.SettingsRefusedExit
		}
	}
	// What does not read is said here, the script then stopping with no line of its own: its
	// "upgrade it" is for a devopsy that could not tell why.
	r, err := remote.ReleaseSettings()
	if err != nil {
		saySettingsUnread(err)
		return remote.SettingsRefusedExit
	}
	if len(args) == 2 && !behindDoor() {
		// A door that does not read stops the script: its names are then no one's to tell. A
		// login shell opens with a warning, where its admin fixes the door's settings.
		d, err := remote.ServerDoor()
		var unread *remote.DoorUnread
		switch {
		case errors.As(err, &unread) && os.Getenv(remote.ShellOpensEnv) != "":
			sayDoorUnread(report.Default(), report.WarnLevel, err)
		case err != nil:
			saySettingsUnread(err)
			return remote.SettingsRefusedExit
		}
		if who, why := doorProjectClash(d, args[0]); who != "" {
			failErr(&report.Failure{Msg: "project " + args[0] + " shares compose names with project user " + who + " here, " + why + ": as the deploy user, devopsy would act on that user's containers and volumes",
				Remedies: []report.Remedy{report.Fix("give the project a name of its own, in project: of .devopsy/config.yaml")}})
			return remote.SettingsRefusedExit
		}
		who, err := doorNameOwner(d, r.Root, args[0], args[1])
		if err != nil {
			failErr(fmt.Errorf("cannot tell whether compose project %s is under a project user's names: %w", args[1], err))
			return remote.SettingsRefusedExit
		}
		if who != "" {
			failErr(&report.Failure{Msg: "compose project " + args[1] + " is project user " + who + "'s on this server: as the deploy user, devopsy would act on that user's containers and volumes",
				Remedies: []report.Remedy{asUserFix("address it as that user:", remote.SessionFrom(os.Getenv).CommandAs(who), "address it as that user, "+who+", by its login in the address")}})
			return remote.SettingsRefusedExit
		}
	}
	images, err := imagesDir()
	if err != nil {
		failErr(err)
		return remote.SettingsRefusedExit
	}
	fmt.Printf("root=%s\nimages=%s\nkeep=%d\nmax_keep=%d\nsnapshot_root=%s\nsnapshot_max_keep=%d\nsnapshot_mirror=%t\nfeatures=%s\n", r.Root, images, r.Keep, r.MaxKeep, r.Snapshots.Root, r.Snapshots.MaxKeep, !r.Snapshots.MirrorsOff(),
		remote.FeaturesList())
	return 0
}

// saySettingsUnread says why the deploy user's settings do not read: the door's own by the code
// its project users are refused with (sayDoorUnread), the error its detail, any other as it is.
func saySettingsUnread(err error) {
	var du *remote.DoorUnread
	if errors.As(err, &du) {
		sayDoorUnread(report.Default(), report.ErrorLevel, err)
		return
	}
	failErr(err)
}

// ownProjectOnly refuses a project user (its login, me) an environment of a project other
// than its own, by its name (door.ProjectOfUser), before the script uploads or changes
// anything: the door would refuse it only once the release is uploaded into the user's home.
// Its fix is the command typed (s's) by the other project's user: the likely mistake is the
// address (a server's variable copied), never the checkout's project, whose rename would
// release this code over the user's own project's environments.
func ownProjectOnly(me, project string, s remote.Session) error {
	own := door.ProjectOfUser(me)
	if own == "" || own == project {
		return nil
	}
	user := door.UserOf(project)
	adds := "if the server has one (its admin adds it with --project-users add " + project + ")"
	return &report.Failure{Msg: me + " works only with project " + own + "'s environments, and this checkout's project is " + project,
		Remedies: []report.Remedy{asUserFix("address it as "+project+"'s project user, "+adds+":", s.CommandAs(user), "address it as "+project+"'s project user, "+user+", by its login in the address, "+adds)}}
}

// asUserFix is the fix offering cmd, the operator's command as another user (CommandAs), under
// text, or words alone when the session carries no command: the user is known, and what is
// missing is the rest of the command, which no placeholder stands for.
func asUserFix(text, cmd, words string) report.Remedy {
	if cmd == "" {
		return report.Fix(words)
	}
	return report.Fix(text, cmd)
}
