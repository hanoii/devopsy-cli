//go:build e2e

package e2e

import (
	"strings"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/setup"
)

// shutdownCompose is two projects for the shutdown's steps: a proxy at priority 100 with no
// healthcheck, and an app whose service waits on its database's health, beside a service whose
// policy is no.
const shutdownCompose = `services:
  proxy:
    image: busybox:1.37
    command: [sleep, infinity]
    restart: unless-stopped
    labels: [devopsy.shutdown.priority=100]
  app:
    image: busybox:1.37
    command: [sleep, infinity]
    restart: unless-stopped
    depends_on:
      db: {condition: service_healthy}
  db:
    image: busybox:1.37
    command: [sleep, infinity]
    restart: unless-stopped
    healthcheck: {test: [CMD, "true"], interval: 1s, start_period: 1s}
  cron:
    image: busybox:1.37
    command: [sleep, infinity]
    restart: "no"
`

// The steps with real Docker (the e2e servers have no systemd, so no units): the stop stops the
// highest priority first, a project by its compose order, then a container of no project, and
// records what comes back; the start starts the lowest priority first, a dependency before its
// service, leaves one whose policy is no down and removes the record.
func TestShutdownStepE2E(t *testing.T) {
	unit, link := setup.BootUnitPath, setup.BootUnitLink
	// What ran before the test runs after it: the stop stops every container of the server.
	before, _ := srv(t, "docker ps -q --no-trunc")
	t.Cleanup(func() {
		srv(t, "docker compose -p shutdown-proxy down -t 0; docker compose -p shutdown-app down -t 0; docker rm -f shutdown-loose; rm -f ~/.config/devopsy/"+setup.ShutdownRecordFile)
		srv(t, "for id in "+strings.Join(strings.Fields(before), " ")+"; do docker start $id; done >/dev/null 2>&1; true")
		asRoot(t, server, "rm -f "+quote(unit)+" "+quote(link))
	})
	if out, code := asRoot(t, server, "mkdir -p "+quote(link[:strings.LastIndex(link, "/")])+" && touch "+quote(unit)+" && ln -sf "+quote(unit)+" "+quote(link)); code != 0 {
		t.Fatalf("the boot unit's link (%d): %s", code, out)
	}
	if out, code := srv(t, "mkdir -p ~/shutdown-e2e && printf '%s' "+quote(shutdownCompose)+" >~/shutdown-e2e/compose.yaml && cd ~/shutdown-e2e && "+
		"docker compose -p shutdown-proxy up -d --wait proxy && docker compose -p shutdown-app up -d --wait app cron && "+
		"docker run -d --name shutdown-loose --restart unless-stopped busybox:1.37 sleep infinity"); code != 0 {
		t.Fatalf("the projects (%d): %s", code, out)
	}
	at := func(container, field string) time.Time {
		t.Helper()
		out, code := srv(t, "docker inspect --format '{{.State."+field+"}}' "+container)
		when, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(out))
		if code != 0 || err != nil {
			t.Fatalf("%s's %s (%d): %s", container, field, code, out)
		}
		return when
	}
	running := func(container string) bool {
		out, _ := srv(t, "docker inspect --format '{{.State.Running}}' "+container)
		return strings.TrimSpace(out) == "true"
	}
	proxy, app, db, cron := "shutdown-proxy-proxy-1", "shutdown-app-app-1", "shutdown-app-db-1", "shutdown-app-cron-1"

	if out, code := srv(t, "devopsy "+remote.ShutdownStepFlag+" stop 2>&1"); code != 0 {
		t.Fatalf("the stop (%d): %s", code, out)
	}
	for _, c := range []string{proxy, app, db, cron, "shutdown-loose"} {
		if running(c) {
			t.Errorf("%s still runs after the stop", c)
		}
	}
	if !at(proxy, "FinishedAt").Before(at(app, "FinishedAt")) || !at(app, "FinishedAt").Before(at(db, "FinishedAt")) || !at(db, "FinishedAt").Before(at("shutdown-loose", "FinishedAt")) {
		t.Errorf("the stop's order: the proxy, the app, its database, then the loose container")
	}
	if !exists(t, "/home/devopsy/.config/devopsy/"+setup.ShutdownRecordFile) {
		t.Errorf("no record after the stop")
	}

	if out, code := srv(t, "devopsy "+remote.ShutdownStepFlag+" start 2>&1"); code != 0 {
		t.Fatalf("the start (%d): %s", code, out)
	}
	for _, c := range []string{proxy, app, db, "shutdown-loose"} {
		if !running(c) {
			t.Errorf("%s down after the start", c)
		}
	}
	if running(cron) {
		t.Errorf("%s, whose policy is no, started", cron)
	}
	if !at(db, "StartedAt").Before(at(app, "StartedAt")) || !at(app, "StartedAt").Before(at(proxy, "StartedAt")) {
		t.Errorf("the start's order: the database, the app, then the proxy")
	}
	if exists(t, "/home/devopsy/.config/devopsy/"+setup.ShutdownRecordFile) {
		t.Errorf("the record left after a start that started everything")
	}
}
