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

// A project user's own hold beside the shutdown's gate, with real releases, a real flock, real
// sudo and a real compose start (the e2e servers have no systemd, so the steps are called as
// their units call them, and the gate's directory is made as the setup's root run makes it). The
// project user's project starts slowly: its web waits on its database's health, which the test
// holds off from outside. While it starts, the gate is open and the deploy user's release, begun
// while the gate was closed, goes on and goes live; the project user's release, begun then too,
// still waits, holding no lock and sending nothing, its user's hold closed. Once the database is
// healthy the project's start ends, with its web up, the hold opens, and only then does the
// project user's release go on and go live.
func TestShutdownStartHoldsAProjectUsersChangesE2E(t *testing.T) {
	door := doorServer(t)
	// The deploy user recorded: a project user's sessions pass its check (checkDeployUser).
	recordDeployUser(t, door, "devopsy")
	deploy := func(script string) (string, int) {
		t.Helper()
		return execIn(t, []string{"-u", "devopsy", "-w", "/home/devopsy", door}, script)
	}
	unit, link := setup.BootUnitPath, setup.BootUnitLink
	record := "/home/devopsy/.config/devopsy/" + setup.ShutdownRecordFile
	own := project(t, "holdown", map[string]string{
		".devopsy/.env":         "DEVOPSY_SERVER=devopsy@doorsrv\n",
		".devopsy/config.yaml":  "project: holdown\ndefaults:\n  mode: image\n  release: up -d --wait\nenvironments:\n  prod: {}\n",
		".devopsy/compose.yaml": "services:\n  web:\n    image: busybox:1.37\n    command: [sleep, infinity]\n    restart: unless-stopped\n    stop_grace_period: 1s\n",
	})
	// The database is healthy unless /tmp/hold is there, in its own layer, which a stop keeps: put
	// there before the stop, it holds the start after it in compose's wait for the database.
	users := doorProject(t, "holddoor", "services:\n  db:\n"+doorService+
		"    command: [sleep, infinity]\n    restart: unless-stopped\n    stop_grace_period: 1s\n"+
		"    healthcheck: {test: [CMD, sh, -c, \"! [ -e /tmp/hold ]\"], interval: 1s, timeout: 5s, retries: 900}\n"+
		"  web:\n"+doorService+
		"    command: [sleep, infinity]\n    restart: unless-stopped\n    stop_grace_period: 1s\n"+
		"    depends_on:\n      db: {condition: service_healthy}\n", nil)
	user := "devopsy-holddoor"
	ownBase, usersBase := "/home/devopsy/holdown/prod", "/home/"+user+"/holddoor/prod"
	ownWeb, usersDB, usersWeb := "holdown-prod-web-1", "holddoor-prod-db-1", "holddoor-prod-web-1"
	hold := setup.ShutdownGate + "." + user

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
		// The gate and the hold first: nothing then waits on them, and the projects' removal goes
		// through.
		doorRoot(t, "pkill -f '[-]-shutdown-step'; rm -f "+quote(setup.ShutdownGate)+" "+quote(hold)+" "+quote(record)+" "+quote(unit)+" "+quote(link)+" /tmp/holdstart.log /tmp/holdstart.code; rmdir "+quote(setup.ShutdownGateDir))
		if strings.Contains(madeDir, "made") {
			doorRoot(t, "rmdir "+quote(activityDir))
		}
		op(t, "/", "pkill -x devopsy; rm -f /tmp/holdown.log /tmp/holdown.code /tmp/holddoor.log /tmp/holddoor.code; true")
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
	there := func(path string) bool {
		_, code := doorRoot(t, "test -e "+quote(path))
		return code == 0
	}
	said := func(log string) string {
		out, _ := op(t, "/", "cat "+log+" 2>/dev/null")
		return out
	}
	ended := func(f string) string {
		out, _ := op(t, "/", "cat "+f+".code 2>/dev/null")
		return strings.TrimSpace(out)
	}
	startSaid := func() string {
		out, _ := doorRoot(t, "cat /tmp/holdstart.log 2>/dev/null")
		return out
	}
	startEnded := func() bool { return there("/tmp/holdstart.code") }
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
	for _, c := range []string{ownWeb, usersDB, usersWeb} {
		if !running(c) {
			t.Fatalf("%s does not run after its release", c)
		}
	}

	// The database held unhealthy from its next start on, then the stop: the gate closed, both
	// projects stopped and recorded.
	if out, code := doorRoot(t, "docker exec -u 0 "+usersDB+" touch /tmp/hold"); code != 0 {
		t.Fatalf("holding the database's health (%d): %s", code, out)
	}
	stopped, code := deploy("devopsy " + remote.ShutdownStepFlag + " stop 2>&1")
	if code != 0 {
		t.Fatalf("the stop (%d): %s", code, stopped)
	}
	if !there(setup.ShutdownGate) {
		t.Fatalf("the gate is open after the stop:\n%s", stopped)
	}
	for _, c := range []string{ownWeb, usersDB, usersWeb} {
		if running(c) || !recorded(c) {
			t.Fatalf("%s after the stop: running %v, in its record %v, want it stopped and recorded:\n%s", c, running(c), recorded(c), stopped)
		}
	}

	// A release begun now, each user's, waits for the gate.
	op(t, "/", "rm -f /tmp/holdown.log /tmp/holdown.code /tmp/holddoor.log /tmp/holddoor.code")
	background(t, own, "devopsy @prod --release; echo exit=$? >/tmp/holdown.code", "/tmp/holdown.log")
	background(t, users, "devopsy @prod --release; echo exit=$? >/tmp/holddoor.code", "/tmp/holddoor.log")
	const waits = "waiting for this server's start after its shutdown"
	for what, log := range map[string]string{"the deploy user's": "/tmp/holdown.log", "the project user's": "/tmp/holddoor.log"} {
		eventually(t, time.Minute, what+" release saying it waits for the gate", func() bool { return strings.Contains(said(log), waits) })
	}

	// The start, as its unit runs it, going on while the test looks: the deploy user's project
	// comes back and the gate opens, the project user's still starting, its database not healthy,
	// under its user's own hold.
	doorRoot(t, "rm -f /tmp/holdstart.log /tmp/holdstart.code")
	if out, code := deploy("nohup sh -c " + quote("devopsy "+remote.ShutdownStepFlag+" start; echo exit=$? >/tmp/holdstart.code") + " >/tmp/holdstart.log 2>&1 </dev/null &"); code != 0 {
		t.Fatalf("starting the start (%d): %s", code, out)
	}
	eventually(t, 2*time.Minute, "the gate opening once the deploy user's project started", func() bool { return !there(setup.ShutdownGate) })
	if !running(ownWeb) {
		t.Errorf("%s down once the gate opened:\n%s", ownWeb, startSaid())
	}
	if !there(hold) {
		t.Fatalf("%s's own hold is open once the gate opened, its project still starting:\n%s", user, startSaid())
	}

	// The deploy user's release goes on and goes live while the project user's project starts.
	eventually(t, 3*time.Minute, "the deploy user's release's end once the gate opened", func() bool { return ended("/tmp/holdown") != "" })
	if log := said("/tmp/holdown.log"); ended("/tmp/holdown") != "exit=0" || !strings.Contains(log, "done "+waits) {
		t.Errorf("the deploy user's release after the gate opened (%s), want it gone live, its wait said done:\n%s", ended("/tmp/holdown"), log)
	}
	if n := releases(ownBase); n != 2 {
		t.Errorf("the deploy user's environment holds %d releases after the gate opened, want its second too", n)
	}
	// The project user's release waits on: its project still starts, its hold closed, no lock
	// held, nothing sent.
	if startEnded() || running(usersWeb) || !there(hold) {
		t.Fatalf("the project user's start did not last past the deploy user's release (the start ended %v, %s runs %v, the hold closed %v): nothing shown of a release waiting at the hold\n%s",
			startEnded(), usersWeb, running(usersWeb), there(hold), startSaid())
	}
	if got := ended("/tmp/holddoor"); got != "" {
		t.Errorf("the project user's release ended (%s) while its project started under its user's hold:\n%s\nthe start:\n%s", got, said("/tmp/holddoor.log"), startSaid())
	}
	if n := releases(usersBase); n != 1 {
		t.Errorf("the project user's environment holds %d releases while its project starts under its user's hold, want its first alone:\n%s", n, said("/tmp/holddoor.log"))
	}
	if out, code := doorRoot(t, "flock -n "+usersBase+"/.lock true 2>&1"); code != 0 {
		t.Errorf("the project user's release holds its environment's release lock while it waits for its user's hold (%d): %s", code, out)
	}
	if strings.Contains(said("/tmp/holddoor.log"), "done "+waits) {
		t.Errorf("the project user's release says its wait done while its user's hold is closed:\n%s", said("/tmp/holddoor.log"))
	}

	// The database healthy: the project's start ends with its web up, and only then the hold opens.
	if out, code := doorRoot(t, "docker exec -u 0 "+usersDB+" rm -f /tmp/hold"); code != 0 {
		t.Fatalf("letting go of the database's health (%d): %s", code, out)
	}
	eventually(t, 2*time.Minute, user+"'s hold opening once its project started", func() bool { return !there(hold) })
	if !running(usersWeb) {
		t.Errorf("%s's hold opened with %s down: its release begins under its project's start\n%s", user, usersWeb, startSaid())
	}
	eventually(t, time.Minute, "the start's end", startEnded)
	if out, _ := doorRoot(t, "cat /tmp/holdstart.code"); strings.TrimSpace(out) != "exit=0" {
		t.Errorf("the start ended %s:\n%s", strings.TrimSpace(out), startSaid())
	}
	if there(setup.ShutdownGate) {
		t.Errorf("the gate is closed after the start:\n%s", startSaid())
	}
	// The record keeps only what did not start: another test's, if any.
	for _, c := range []string{ownWeb, usersDB, usersWeb} {
		if recorded(c) {
			t.Errorf("%s still in the record after the start:\n%s", c, startSaid())
		}
	}

	// The project user's release then goes on and goes live.
	eventually(t, 3*time.Minute, "the project user's release's end once its user's hold opened", func() bool { return ended("/tmp/holddoor") != "" })
	if log := said("/tmp/holddoor.log"); ended("/tmp/holddoor") != "exit=0" || !strings.Contains(log, "done "+waits) {
		t.Errorf("the project user's release after its user's hold opened (%s), want it gone live, its wait said done:\n%s", ended("/tmp/holddoor"), log)
	}
	if n := releases(usersBase); n != 2 {
		t.Errorf("the project user's environment holds %d releases after its user's hold opened, want its second too", n)
	}
	for _, c := range []string{ownWeb, usersDB, usersWeb} {
		if !running(c) {
			t.Errorf("%s down after the releases that waited", c)
		}
	}
}
