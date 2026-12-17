//go:build e2e

package e2e

import (
	"strings"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/setup"
)

// The start after a shutdown holds a project user's release lock as that user, through the
// door's sudo rule for it, which the unit tests fake or run as their own user: with a project
// user's container in the shutdown's record and a release of that user's holding its
// environment's lock (in its prepare step), the hold asked through sudo says busy and exits 75
// past its wait, and the start waits, its hold running as the project user and the container
// left down; once the release ends (its prepare step fails, so nothing live changed), the start
// starts the container, removes the record and ends, and the hold's process and its sudo are
// gone, the lock free.
// The record is written by hand, with the container stopped as the stop does: the real stop
// stops every container of the server, the lane's other tests' included.
func TestShutdownStartHoldsAProjectUsersLock(t *testing.T) {
	dir := doorProject(t, "doorboot", `services:
  web:
`+doorService+`    command: [sleep, infinity]
    restart: unless-stopped
`, map[string]string{
		".devopsy/config.yaml":   "project: doorboot\ndefaults:\n  mode: image\nenvironments:\n  prod:\n    release: {prepare: [wait], run: deploy}\n    rollback: deploy\n",
		".devopsy/commands/wait": "#!/bin/sh\n## Description: waits while ~/wait-prepare exists, then fails if ~/fail-prepare does\nwhile [ -e \"$HOME/wait-prepare\" ]; do : >\"$HOME/preparing\"; echo waiting; sleep 0.2; done\n[ ! -e \"$HOME/fail-prepare\" ]\n",
	})
	user := "devopsy-doorboot"
	record := "/home/devopsy/.config/devopsy/" + setup.ShutdownRecordFile
	startLog, startCode := "/tmp/doorboot-start.log", "/tmp/doorboot-start.code"
	as := func(script string) (string, int) {
		t.Helper()
		out, code := execIn(t, []string{"-u", user, "-w", "/home/" + user, doorServer(t)}, script)
		return strings.TrimSpace(out), code
	}
	deploy := func(script string) (string, int) {
		t.Helper()
		out, code := execIn(t, []string{"-u", "devopsy", "-w", "/home/devopsy", doorServer(t)}, script)
		return strings.TrimSpace(out), code
	}
	t.Cleanup(func() {
		op(t, "/", "pkill -9 -f '^devopsy @prod'; pkill -9 -x ssh; true")
		as("rm -f wait-prepare fail-prepare preparing")
		doorRoot(t, "pkill -f '[-]-shutdown-step'; pkill -f '[-]-door-hold'; rm -f "+record+" "+startLog+" "+startCode+"; true")
	})
	lockFree := func() bool {
		t.Helper()
		_, code := as("flock -n doorboot/prod/.lock true")
		return code == 0
	}
	// held are the hold's processes that still run: the project user's (the hold itself) and
	// its sudo, a zombie left out (the server's init here reaps none); the pattern's bracket
	// keeps it from matching the shell that runs it.
	held := func() string {
		t.Helper()
		out, _ := doorRoot(t, "for p in $(pgrep -f '[-]-door-hold'); do ps -o stat=,user=,args= -p $p; done | grep -v '^Z'")
		return strings.TrimSpace(out)
	}
	startSaid := func() string {
		t.Helper()
		out, _ := deploy("cat " + startLog + " 2>&1")
		return out
	}
	if out, code := op(t, dir, "devopsy @prod --release"); code != 0 {
		t.Fatalf("a first release (%d):\n%s", code, out)
	}

	// As a shutdown's stop leaves it: the container stopped by hand, its id in the record.
	id, code := deploy(`id=$(docker ps -q --no-trunc --filter label=com.docker.compose.project=doorboot-prod) && [ -n "$id" ] &&
docker stop -t 0 "$id" >/dev/null && (umask 077; printf '%s\n' "$id" >` + record + `) && echo "$id"`)
	if code != 0 || id == "" {
		t.Fatalf("the container stopped and recorded (%d): %s", code, id)
	}
	running := func() bool {
		t.Helper()
		out, _ := deploy("docker inspect --format '{{.State.Running}}' " + id)
		return out == "true"
	}

	// A release of the project user's right after the boot, held in its prepare step, under
	// its release lock.
	as("rm -f preparing; touch wait-prepare fail-prepare")
	background(t, dir, fast()+" devopsy @prod --release", "/tmp/doorboot.log")
	eventually(t, time.Minute, "the release's prepare step waiting", func() bool { _, code := as("test -e preparing"); return code == 0 })
	if lockFree() {
		t.Fatalf("the release holds no lock in its prepare step")
	}
	// The hold as the start asks for it, by the deploy user's sudo rule: past its wait it has
	// said busy and exits 75 (doorHoldBusy), by which the start tells a lock still held from a
	// hold that failed. Its stdin stays open meanwhile, as the start keeps it.
	if out, code := deploy("sleep 3 | sudo -n -u " + user + " /usr/local/bin/devopsy --door-hold /home/" + user + "/doorboot/prod 1s"); code != 75 || out != "busy" {
		t.Errorf("the hold of a lock a release holds, through sudo: %q, exit %d, want busy and 75", out, code)
	}

	if out, code := deploy("rm -f " + startLog + " " + startCode + "; nohup sh -c 'devopsy " + remote.ShutdownStepFlag + " start; echo exit=$? >" + startCode + "' >" + startLog + " 2>&1 </dev/null &"); code != 0 {
		t.Fatalf("starting the start (%d): %s", code, out)
	}
	// The hold runs as the project user, and the start says it waits.
	eventually(t, time.Minute, "the hold running as the project user", func() bool {
		out, _ := doorRoot(t, "pgrep -u "+user+" -f '[-]-door-hold'")
		return strings.TrimSpace(out) != ""
	})
	eventually(t, time.Minute, "the start saying it waits for the lock", func() bool {
		return strings.Contains(startSaid(), "waiting for doorboot-prod's release lock")
	})
	if _, code := deploy("test -e " + startCode); code == 0 {
		t.Errorf("the start ended while the release held the lock:\n%s", startSaid())
	}
	if running() {
		t.Errorf("the container started while the release held its environment's lock:\n%s", startSaid())
	}

	// The release ends, failing before its switch: nothing live changed, the lock is free.
	as("rm -f wait-prepare")
	took := eventually(t, 2*time.Minute, "the start's end", func() bool { _, code := deploy("test -e " + startCode); return code == 0 })
	t.Logf("the start ended %s after the release let go:\n%s", took, startSaid())
	if out, _ := deploy("cat " + startCode); out != "exit=0" {
		t.Errorf("the start: %s\n%s", out, startSaid())
	}
	if !running() {
		t.Errorf("the container is down after the start:\n%s", startSaid())
	}
	if _, code := deploy("test -e " + record); code == 0 {
		t.Errorf("the record left after a start that started everything:\n%s", startSaid())
	}
	eventually(t, 20*time.Second, "the hold and its sudo gone", func() bool { return held() == "" })
	if !lockFree() {
		t.Errorf("the release lock still held after the start: %s", held())
	}
}
