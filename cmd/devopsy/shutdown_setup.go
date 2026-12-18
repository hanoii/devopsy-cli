package main

import (
	"bytes"
	"fmt"
	"os"
	"strconv"

	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/setup"
)

// shutdownWant is the ordered shutdown as the setup wants it on h: its units' texts, for this
// server's devopsy run as the login the setup runs as, where its config is as the session has
// it (shutdownEnv); a path or a name no unit file holds is the item's refusal.
func shutdownWant(h setupHost) (stop, start string, refusal *setup.Refusal) {
	stop, start, err := setup.ShutdownUnitTexts(devopsyPath(), remote.ShutdownStepFlag, loginOn(h).name, shutdownEnv(os.Getenv))
	if err != nil {
		return "", "", &setup.Refusal{Item: setup.ItemShutdown, Message: "the ordered shutdown's units cannot hold " + err.Error(),
			Fix: "use only letters, digits and / . _ - in the path of the server's devopsy and in the deploy user's DEVOPSY_HOME or XDG_CONFIG_HOME"}
	}
	return stop, start, nil
}

// shutdownEnv is what of getenv says where the deploy user's config is, as a unit's
// Environment= lines take it: a unit runs with none of a login's environment.
func shutdownEnv(getenv func(string) string) []string {
	var env []string
	for _, k := range []string{"DEVOPSY_HOME", "XDG_CONFIG_HOME"} {
		if v := getenv(k); v != "" {
			env = append(env, k+"="+v)
		}
	}
	return env
}

// shutdownFacts are the ordered shutdown's files on h against stop and start, devopsy's texts,
// their links, and its state besides them: the stop's unit there and not active, a record no
// start took with none under way.
func shutdownFacts(h setupHost, stop, start string) ([]setup.FileFact, *setup.ShutdownFact) {
	files := []setup.FileFact{fileFact(h, setup.ItemShutdown, setup.ShutdownUnitPath, stop), fileFact(h, setup.ItemShutdown, setup.BootUnitPath, start)}
	for _, l := range setup.ShutdownLinks {
		to, _ := os.Readlink(h.path(l[0]))
		files = append(files, setup.FileFact{Item: setup.ItemShutdown, Path: l[0], Link: l[1], InSync: to == l[1], Missing: to == ""})
	}
	var fact setup.ShutdownFact
	if exists(h.path(setup.ShutdownUnitPath)) {
		fact.Inactive = unitShow(setup.ShutdownUnit, "ActiveState") != "active"
	}
	// The boot unit runs once Docker started: while Docker starts, its start is queued, no
	// W0017 yet.
	starting := unitShow(setup.BootUnit, "ActiveState") == "activating" || unitShow("docker.service", "ActiveState") == "activating"
	if record := setup.ShutdownRecordPath(remote.UserConfigFile()); record != "" && exists(record) && !starting {
		fact.Left = record
	}
	if !starting {
		fact.Closed, fact.Held = gateClosed(h.path(setup.ShutdownGate)), userGates(h.path(setup.ShutdownGate))
	}
	if fi, err := os.Stat(h.path(setup.ShutdownGateDir)); err != nil || !fi.IsDir() || fi.Mode().Perm() != setup.ShutdownGateDirMode || !ownedByMe(h.path(setup.ShutdownGateDir)) {
		fact.GateDir = true
	}
	return files, &fact
}

// applyShutdown installs the ordered shutdown as root through its own run (remote.ShutdownInstall),
// its failures said at level (remote.FailLevel): the units put as rd wants them, linked, the
// stop's unit started, and the start's queued for a record no start took (f). It says what it
// did, and returns whether it changed anything.
func applyShutdown(h setupHost, f setup.Facts, rd setupRead, level string) (bool, error) {
	boot := ""
	if f.Shutdown.Waiting() {
		boot = "1"
	}
	var out bytes.Buffer
	say := func(l string) bool {
		return hasLine(l, remote.SetupPut) || hasLine(l, remote.ShutdownLinked) || l == remote.ShutdownStarted || l == remote.ShutdownQueued
	}
	run := hostRun{Write: true, PID: true, Script: remote.ShutdownInstall, Args: []string{h.root, rd.shutdownStop, rd.shutdownStart, boot, level, strconv.Itoa(os.Getuid())}}
	_, err := run.runSaid(&out, say, nil, func(err error) error { return fmt.Errorf("the ordered shutdown's run as root: %w", err) })
	o := out.String()
	gate := hasLine(o, remote.SetupPut+" "+setup.ShutdownGateDir)
	installed := hasLine(o, remote.SetupPut+" "+setup.ShutdownUnitPath) || hasLine(o, remote.SetupPut+" "+setup.BootUnitPath) || hasLine(o, remote.ShutdownLinked)
	if gate && !installed {
		report.Info("put "+setup.ShutdownGateDir, "a shutdown's hold on new changes is a file there: from a shutdown, no release or other change begins until "+setup.BootUnit+" has started the deploy user's projects")
	}
	if installed {
		report.Info("installed the ordered shutdown", "at a shutdown the projects stop by their priority before Docker stops, and start again after Docker starts")
	}
	if hasLine(o, remote.ShutdownStarted) && !installed {
		report.Info("started " + setup.ShutdownUnit + ": the next shutdown stops the projects in order")
	}
	if hasLine(o, remote.ShutdownQueued) {
		report.Info("started "+setup.BootUnit+", which starts again what the last shutdown stopped", "it goes on after this setup ends, for up to "+boundWords(shutdownStartBound))
	}
	return installed || gate || hasLine(o, remote.ShutdownStarted) || hasLine(o, remote.ShutdownQueued), err
}
