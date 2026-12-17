//go:build e2e

package e2e

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/setup"
)

// The shutdown's gate with real releases, a real flock and real sudo, on a server with a project
// user (the e2e servers have no systemd, so the steps are called as their units call them, and
// the gate's directory is made as the setup's root run makes it): the stop closes the gate and
// records what it stops, a project user's project included; a release begun while the gate is
// closed, the deploy user's and a project user's, holds no release lock, says it waits and
// uploads nothing; the start starts both projects again, the project user's once its cut was
// read as that user through sudo, takes them out of the record and opens the gate; both
// releases then go on and go live.
func TestShutdownGateE2E(t *testing.T) {
	door := doorServer(t)
	// The deploy user recorded: a project user's sessions pass its check (checkDeployUser).
	recordDeployUser(t, door, "devopsy")
	deploy := func(script string) (string, int) {
		t.Helper()
		return execIn(t, []string{"-u", "devopsy", "-w", "/home/devopsy", door}, script)
	}
	unit, link := setup.BootUnitPath, setup.BootUnitLink
	record := "/home/devopsy/.config/devopsy/" + setup.ShutdownRecordFile
	own := project(t, "gateown", map[string]string{
		".devopsy/.env":         "DEVOPSY_SERVER=devopsy@doorsrv\n",
		".devopsy/config.yaml":  "project: gateown\ndefaults:\n  mode: image\n  release: up -d --wait\nenvironments:\n  prod: {}\n",
		".devopsy/compose.yaml": "services:\n  web:\n    image: busybox:1.37\n    command: [sleep, infinity]\n    restart: unless-stopped\n    stop_grace_period: 1s\n",
	})
	users := doorProject(t, "gatedoor", "services:\n  web:\n"+doorService+"    command: [sleep, infinity]\n    restart: unless-stopped\n    stop_grace_period: 1s\n", nil)
	ownBase, usersBase := "/home/devopsy/gateown/prod", "/home/devopsy-gatedoor/gatedoor/prod"
	ownWeb, usersWeb := "gateown-prod-web-1", "gatedoor-prod-web-1"

	// What ran before the test runs after it: the stop stops every container of the server.
	before, _ := deploy("docker ps -q --no-trunc")
	// The gate's directory as the setup makes it, the deploy user's, under the activity log's,
	// root's, which others only enter; and the boot unit's link, without which a stop refuses.
	madeDir, code := doorRoot(t, `set -e
if [ ! -d `+quote(activityDir)+` ]; then mkdir -p `+quote(activityDir)+`; chgrp devopsy `+quote(activityDir)+`; chmod `+fmt.Sprintf("%o", setup.ActivityDirMode)+` `+quote(activityDir)+`; echo made; fi
install -d -o devopsy -m `+fmt.Sprintf("%o", setup.ShutdownGateDirMode)+` `+quote(setup.ShutdownGateDir)+`
mkdir -p `+quote(link[:strings.LastIndex(link, "/")])+`
touch `+quote(unit)+`
ln -sf `+quote(unit)+` `+quote(link))
	if code != 0 {
		t.Fatalf("the gate's directory and the boot unit's link (%d): %s", code, madeDir)
	}
	t.Cleanup(func() {
		// The gate first: nothing then waits on it, and the projects' removal goes through.
		doorRoot(t, "pkill -f '[-]-shutdown-step'; rm -f "+quote(setup.ShutdownGate)+" "+quote(record)+" "+quote(unit)+" "+quote(link)+"; rmdir "+quote(setup.ShutdownGateDir))
		if strings.Contains(madeDir, "made") {
			doorRoot(t, "rmdir "+quote(activityDir))
		}
		op(t, "/", "pkill -x devopsy; rm -f /tmp/gateown.log /tmp/gateown.code /tmp/gatedoor.log /tmp/gatedoor.code; true")
		op(t, own, "devopsy @prod --destroy --yes")
		op(t, users, "devopsy @prod --destroy --yes")
		deploy("for id in " + strings.Join(strings.Fields(before), " ") + "; do docker start $id; done >/dev/null 2>&1; true")
	})

	for what, dir := range map[string]string{"the deploy user's": own, "the project user's": users} {
		if out, code := op(t, dir, "devopsy @prod --release"); code != 0 {
			t.Fatalf("%s first release (%d):\n%s", what, code, out)
		}
	}
	running := func(container string) bool {
		out, _ := doorRoot(t, "docker inspect --format '{{.State.Running}}' "+container)
		return strings.TrimSpace(out) == "true"
	}
	releases := func(base string) int {
		t.Helper()
		out, code := doorRoot(t, "ls "+base+"/releases")
		if code != 0 {
			t.Fatalf("the releases of %s (%d): %s", base, code, out)
		}
		return len(strings.Fields(out))
	}
	gateClosed := func() bool {
		_, code := doorRoot(t, "test -e "+quote(setup.ShutdownGate))
		return code == 0
	}
	for _, c := range []string{ownWeb, usersWeb} {
		if !running(c) {
			t.Fatalf("%s does not run after its release", c)
		}
	}

	// The stop: the gate closed, both projects stopped and recorded.
	stopped, code := deploy("devopsy " + remote.ShutdownStepFlag + " stop 2>&1")
	if code != 0 {
		t.Fatalf("the stop (%d): %s", code, stopped)
	}
	if !gateClosed() {
		t.Fatalf("the gate is open after the stop:\n%s", stopped)
	}
	// recorded says whether the record, if there, holds container's id.
	recorded := func(container string) bool {
		t.Helper()
		id, _ := doorRoot(t, "docker ps -aq --no-trunc --filter name='^"+container+"$'")
		if id = strings.TrimSpace(id); id == "" {
			t.Fatalf("no container %s", container)
		}
		out, _ := doorRoot(t, "cat "+quote(record)+" 2>/dev/null")
		return strings.Contains(out, id)
	}
	for _, c := range []string{ownWeb, usersWeb} {
		if running(c) {
			t.Errorf("%s still runs after the stop:\n%s", c, stopped)
		}
		if !recorded(c) {
			t.Errorf("%s is not in the stop's record:\n%s", c, stopped)
		}
	}

	// A release begun now, each user's, waits for the gate, holding no lock and sending nothing.
	op(t, "/", "rm -f /tmp/gateown.log /tmp/gateown.code /tmp/gatedoor.log /tmp/gatedoor.code")
	background(t, own, "devopsy @prod --release; echo exit=$? >/tmp/gateown.code", "/tmp/gateown.log")
	background(t, users, "devopsy @prod --release; echo exit=$? >/tmp/gatedoor.code", "/tmp/gatedoor.log")
	const waits = "waiting for this server's start after its shutdown"
	said := func(log string) string {
		out, _ := op(t, "/", "cat "+log+" 2>/dev/null")
		return out
	}
	for what, log := range map[string]string{"the deploy user's": "/tmp/gateown.log", "the project user's": "/tmp/gatedoor.log"} {
		eventually(t, time.Minute, what+" release saying it waits for the gate", func() bool { return strings.Contains(said(log), waits) })
	}
	for what, base := range map[string]string{"the deploy user's": ownBase, "the project user's": usersBase} {
		if n := releases(base); n != 1 {
			t.Errorf("%s environment holds %d releases while the gate is closed, want its first alone", what, n)
		}
		if out, code := doorRoot(t, "flock -n "+base+"/.lock true 2>&1"); code != 0 {
			t.Errorf("%s release holds its environment's release lock while it waits for the gate (%d): %s", what, code, out)
		}
	}
	for _, code := range []string{"/tmp/gateown.code", "/tmp/gatedoor.code"} {
		if out, _ := op(t, "/", "cat "+code+" 2>/dev/null"); out != "" {
			t.Errorf("a release ended (%s) while the gate was closed:\n%s\n%s", strings.TrimSpace(out), said("/tmp/gateown.log"), said("/tmp/gatedoor.log"))
		}
	}

	// The start: both projects back, the project user's once its cut was read as that user, and
	// out of the record (which keeps only what did not start: another test's, if any), the gate
	// open.
	out, code := deploy("devopsy " + remote.ShutdownStepFlag + " start 2>&1")
	if code != 0 {
		t.Fatalf("the start (%d): %s", code, out)
	}
	for _, c := range []string{ownWeb, usersWeb} {
		if !running(c) {
			t.Errorf("%s down after the start:\n%s", c, out)
		}
		if recorded(c) {
			t.Errorf("%s still in the record after the start:\n%s", c, out)
		}
	}
	if gateClosed() {
		t.Fatalf("the gate is still closed after the start:\n%s", out)
	}

	// The releases go on and go live.
	for what, f := range map[string]string{"the deploy user's": "/tmp/gateown", "the project user's": "/tmp/gatedoor"} {
		var ended string
		eventually(t, 3*time.Minute, what+" release's end once the gate opened", func() bool {
			ended, _ = op(t, "/", "cat "+f+".code 2>/dev/null")
			return ended != ""
		})
		if log := said(f + ".log"); strings.TrimSpace(ended) != "exit=0" || !strings.Contains(log, "done "+waits) {
			t.Errorf("%s release after the gate opened (%s), want it gone live, its wait said done:\n%s", what, strings.TrimSpace(ended), log)
		}
	}
	for what, base := range map[string]string{"the deploy user's": ownBase, "the project user's": usersBase} {
		if n := releases(base); n != 2 {
			t.Errorf("%s environment holds %d releases after the gate opened, want its second too", what, n)
		}
	}
	for _, c := range []string{ownWeb, usersWeb} {
		if !running(c) {
			t.Errorf("%s down after the release that waited for the gate", c)
		}
	}
}
