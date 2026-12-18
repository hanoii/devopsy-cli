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

// A deploy user's release still under way once the stop's wait for it ended, with a real
// release, a real flock and the stop's own minute, which nothing shortens (the e2e servers have
// no systemd, so the steps are called as their units call them, and the gate's directory is made
// as the setup's root run makes it): the stop waits its minute, leaves that environment's
// project running and out of the record, its release still holding its lock, stops and records
// the other project, and marks the gate, by which the start after it starts by its containers'
// ids the project where an operation was cut before the shutdown (under a gate not marked it
// would stay down). The start leaves the busy project as it is, and the release then goes live.
func TestShutdownStopLeavesABusyEnvironmentE2E(t *testing.T) {
	unit, link := setup.BootUnitPath, setup.BootUnitLink
	record := "/home/devopsy/.config/devopsy/" + setup.ShutdownRecordFile
	compose := "services:\n  web:\n    image: busybox:1.37\n    command: [sleep, infinity]\n    restart: unless-stopped\n    stop_grace_period: 1s\n"
	// Its release's prepare waits while ~/stopheld-wait is there, holding the release lock.
	held := project(t, "stopheld", map[string]string{
		".devopsy/config.yaml":   "project: stopheld\nenvironments:\n  prod:\n    mode: image\n    release: {prepare: [wait], run: up -d --wait}\n",
		".devopsy/compose.yaml":  compose,
		".devopsy/commands/wait": "#!/bin/sh\n## Description: waits while ~/stopheld-wait exists\nwhile [ -e \"$HOME/stopheld-wait\" ]; do : >\"$HOME/stopheld-preparing\"; echo waiting; sleep 0.2; done\n",
	})
	free := project(t, "stopfree", map[string]string{
		".devopsy/config.yaml":  "project: stopfree\nenvironments:\n  prod:\n    mode: image\n    release: up -d --wait\n",
		".devopsy/compose.yaml": compose,
	})
	heldWeb, freeWeb := "stopheld-prod-web-1", "stopfree-prod-web-1"
	mark := "stopfree/prod/" + remote.SyncIncompleteFile

	// What ran before the test runs after it: the stop stops every container of the server.
	before, _ := srv(t, "docker ps -q --no-trunc")
	// The gate's directory as the setup makes it, the deploy user's, under the activity log's,
	// root's, which others only enter; and the boot unit's link, without which a stop refuses.
	madeDir, code := asRoot(t, server, `set -e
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
		asRoot(t, server, "pkill -f '[-]-shutdown-step'; rm -f "+quote(setup.ShutdownGate)+" "+quote(record)+" "+quote(unit)+" "+quote(link)+"; rmdir "+quote(setup.ShutdownGateDir))
		if strings.Contains(madeDir, "made") {
			asRoot(t, server, "rmdir "+quote(activityDir))
		}
		// The release held in its prepare ends with its session, its lock let go.
		op(t, "/", "pkill -x devopsy; rm -f /tmp/stopheld.log /tmp/stopheld.code; true")
		srv(t, "rm -f stopheld-wait stopheld-preparing "+quote(mark))
		op(t, held, "devopsy @server:prod --destroy --yes")
		op(t, free, "devopsy @server:prod --destroy --yes")
		srv(t, "for id in "+strings.Join(strings.Fields(before), " ")+"; do docker start $id; done >/dev/null 2>&1; true")
	})

	for what, dir := range map[string]string{"the held project's": held, "the free project's": free} {
		if out, code := op(t, dir, "devopsy @server:prod --release"); code != 0 {
			t.Fatalf("%s first release (%d):\n%s", what, code, out)
		}
	}
	running := func(container string) bool {
		out, _ := srv(t, "docker inspect --format '{{.State.Running}}' "+container)
		return strings.TrimSpace(out) == "true"
	}
	// recorded says whether the record, if there, holds container's id.
	recorded := func(container string) bool {
		t.Helper()
		id, _ := srv(t, "docker ps -aq --no-trunc --filter name='^"+container+"$'")
		if id = strings.TrimSpace(id); id == "" {
			t.Fatalf("no container %s", container)
		}
		out, _ := srv(t, "cat "+quote(record)+" 2>/dev/null")
		return strings.Contains(out, id)
	}
	gateClosed := func() bool {
		_, code := srv(t, "test -e "+quote(setup.ShutdownGate))
		return code == 0
	}
	ended := func() string {
		out, _ := op(t, "/", "cat /tmp/stopheld.code 2>/dev/null")
		return strings.TrimSpace(out)
	}
	for _, c := range []string{heldWeb, freeWeb} {
		if !running(c) {
			t.Fatalf("%s does not run after its release", c)
		}
	}

	// An operation cut in the free project's environment before the shutdown: a sync's mark.
	if out, code := srv(t, `printf '2026-01-01T00:00:00Z\tcopy\tvm1:prod\n' >`+quote(mark)); code != 0 {
		t.Fatalf("the sync's mark (%d): %s", code, out)
	}
	// A second release of the held project, waiting in its prepare with its release lock held.
	srv(t, "rm -f stopheld-preparing; touch stopheld-wait")
	op(t, "/", "rm -f /tmp/stopheld.log /tmp/stopheld.code")
	background(t, held, "devopsy @server:prod --release; echo exit=$? >/tmp/stopheld.code", "/tmp/stopheld.log")
	eventually(t, time.Minute, "the held release's prepare waiting", func() bool { return exists(t, "stopheld-preparing") })
	if lockFree(t, "stopheld/prod/.lock") {
		t.Fatalf("the release waiting in its prepare holds no release lock")
	}

	// The stop: its minute waited for the release, whose project it then leaves running and out
	// of the record; the other project stopped and recorded; the gate closed.
	began := time.Now()
	stopped, code := srv(t, "devopsy "+remote.ShutdownStepFlag+" stop 2>&1")
	took := time.Since(began)
	if code != 0 {
		t.Fatalf("the stop (%d): %s", code, stopped)
	}
	if took < time.Minute {
		t.Errorf("the stop ended in %s, a release under way: want its minute's wait for it\n%s", took.Round(time.Second), stopped)
	}
	if !gateClosed() {
		t.Fatalf("the gate is open after the stop:\n%s", stopped)
	}
	if !running(heldWeb) {
		t.Errorf("%s stopped, its environment's release still under way:\n%s", heldWeb, stopped)
	}
	if recorded(heldWeb) {
		t.Errorf("%s is in the stop's record, its environment's release still under way:\n%s", heldWeb, stopped)
	}
	if running(freeWeb) {
		t.Errorf("%s still runs after the stop:\n%s", freeWeb, stopped)
	}
	if !recorded(freeWeb) {
		t.Errorf("%s is not in the stop's record:\n%s", freeWeb, stopped)
	}
	if lockFree(t, "stopheld/prod/.lock") || ended() != "" {
		log, _ := op(t, "/", "cat /tmp/stopheld.log 2>/dev/null")
		t.Errorf("the release the stop left running ended (%s) or let go of its lock:\n%s\n%s", ended(), stopped, log)
	}

	// The start: the free project, an operation cut there before the shutdown, starts by its
	// containers' ids, which only a gate the stop marked over its own record allows; the busy
	// project stays as it is; the gate opens.
	out, code := srv(t, "devopsy "+remote.ShutdownStepFlag+" start 2>&1")
	if code != 0 {
		t.Fatalf("the start (%d): %s", code, out)
	}
	if !running(freeWeb) {
		t.Errorf("%s down after the start, the cut in its environment from before the shutdown: the stop did not mark the gate over its record\nthe stop:\n%s\nthe start:\n%s", freeWeb, stopped, out)
	}
	if recorded(freeWeb) {
		t.Errorf("%s still in the record after the start:\n%s", freeWeb, out)
	}
	if !running(heldWeb) {
		t.Errorf("%s down after the start:\n%s", heldWeb, out)
	}
	if gateClosed() {
		t.Fatalf("the gate is still closed after the start:\n%s", out)
	}

	// The release the stop left goes on and goes live.
	srv(t, "rm -f stopheld-wait")
	eventually(t, 3*time.Minute, "the held release's end", func() bool { return ended() != "" })
	if got := ended(); got != "exit=0" {
		log, _ := op(t, "/", "cat /tmp/stopheld.log 2>/dev/null")
		t.Errorf("the release the stop left running ended %s, want it gone live:\n%s", got, log)
	}
	if n, _ := srv(t, "ls stopheld/prod/releases | wc -l"); strings.TrimSpace(n) != "2" {
		t.Errorf("the held environment holds %s releases, want its second too", strings.TrimSpace(n))
	}
	if !running(heldWeb) {
		t.Errorf("%s down after the release the stop left running", heldWeb)
	}
}
