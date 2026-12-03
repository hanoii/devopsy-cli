//go:build e2e

package e2e

import (
	"strings"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/uids"
)

// forwardWeb is a service answering only on its own loopback, port 8000: an index and a file
// larger than a stream's window.
const forwardWeb = `    command: [sh, -c, "mkdir -p /tmp/w && echo hello-fwd >/tmp/w/index.html && head -c 600000 /dev/zero >/tmp/w/big && exec httpd -f -p 127.0.0.1:8000 -h /tmp/w"]
`

// startForwardE2E runs devopsy @prod --forward 9000:web:8000 in the background on the
// operator, with the tests' beat, and waits for its listening line; its output goes to log,
// its exit to log.code.
func startForwardE2E(t *testing.T, dir, log string) {
	t.Helper()
	startForwardTo(t, dir, log, "web")
}

// startForwardTo is startForwardE2E for another service's port 8000.
func startForwardTo(t *testing.T, dir, log, service string) {
	t.Helper()
	op(t, "/", "rm -f "+log+" "+log+".code")
	background(t, dir, "export "+fast()+"; devopsy @prod --forward 9000:"+service+":8000; echo exit=$? >"+log+".code", log)
	t.Cleanup(func() { op(t, "/", "pkill -KILL -f '^devopsy @prod --forward' || true") })
	eventually(t, time.Minute, "the forward's listening line", func() bool {
		out, _ := op(t, "/", "cat "+log)
		return strings.Contains(out, "forwarding 127.0.0.1:9000 to "+service+":8000")
	})
}

// forwardExit waits for the forward started by startForwardE2E to end and returns its
// "exit=<code>" and its output.
func forwardExit(t *testing.T, log string, within time.Duration) (string, string) {
	t.Helper()
	var code string
	eventually(t, within, "the forward's end", func() bool {
		code, _ = op(t, "/", "cat "+log+".code 2>/dev/null")
		return code != ""
	})
	out, _ := op(t, "/", "cat "+log)
	return strings.TrimSpace(code), out
}

// forwardRelays lists, on the server, the relays running for compose name env: per line, its
// user and its devopsy.door label.
func forwardRelays(t *testing.T, as func(*testing.T, string) (string, int), env string) string {
	t.Helper()
	out, _ := as(t, `for c in $(docker ps -q --filter label=devopsy.task=forward --filter label=devopsy.env=`+env+`); do docker inspect --format '{{.Config.User}} {{index .Config.Labels "devopsy.door"}}' "$c"; done`)
	return strings.TrimSpace(out)
}

// forwardConnections checks two connections at once through the forward: a slow download
// larger than a stream's window, and the index fetched while it runs.
func forwardConnections(t *testing.T) {
	t.Helper()
	out, code := op(t, "/", `curl -s --limit-rate 150k -o /tmp/fwd-big http://127.0.0.1:9000/big & big=$!
sleep 1
curl -s http://127.0.0.1:9000/
wait $big || echo "big failed: $?"
wc -c </tmp/fwd-big`)
	if code != 0 || !strings.Contains(out, "hello-fwd") || !strings.HasSuffix(strings.TrimSpace(out), "600000") {
		t.Errorf("two connections at once (%d):\n%s", code, out)
	}
}

// claimedUID is the uid the server's claims give project's environment env.
func claimedUID(t *testing.T, as func(*testing.T, string) (string, int), project, env string) string {
	t.Helper()
	o, err := uids.EnvOwner(project, "", env)
	if err != nil {
		t.Fatal(err)
	}
	out, code := as(t, "readlink /home/devopsy/"+cli.UIDsDir+"/"+o.String())
	if code != 0 {
		t.Fatalf("%s's claim (%d): %s", o, code, out)
	}
	return strings.TrimSpace(out)
}

// A service's port that answers only on its container's loopback, forwarded to the
// operator's 127.0.0.1: two connections at once, one past a stream's window; the relay runs
// as the environment's uid; a Ctrl-C ends it with 130 and the relay with it; a restart of the
// service's container ends it with 1, saying so, and so does a restart of a service whose pid
// namespace is the host's or another service's, which the kernel ends no relay for: the relay,
// as the environment's uid, watches the target's process, another user's, by the pid its
// namespace gives it.
func TestForwardE2E(t *testing.T) {
	dir := project(t, "fwd", map[string]string{
		".devopsy/.env":        "DEVOPSY_SERVER=server\n",
		".devopsy/config.yaml": "project: fwd\ndefaults:\n  mode: image\n  release: deploy\nenvironments:\n  prod: {}\n",
		".devopsy/compose.yaml": "services:\n  web:\n    image: busybox:1.37\n" + forwardWeb +
			"  onhost:\n    image: busybox:1.37\n    pid: host\n" + forwardWeb +
			"  shared:\n    image: busybox:1.37\n    pid: service:web\n" + forwardWeb,
		".devopsy/commands/deploy": "#!/bin/sh\n## Description: starts the project\nexec devopsy up -d --wait\n",
	})
	if out, code := op(t, dir, "devopsy @prod --release"); code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	log := "/tmp/fwd.log"
	startForwardE2E(t, dir, log)
	forwardConnections(t)
	uid := claimedUID(t, srv, "fwd", "prod")
	if got := forwardRelays(t, srv, "fwd-prod"); got != uid+":"+uid {
		t.Errorf("the relay runs as %q, not %s's", got, uid)
	}
	op(t, "/", "pkill -INT -f '^devopsy @prod --forward'")
	if code, out := forwardExit(t, log, 30*time.Second); code != "exit=130" {
		t.Errorf("a Ctrl-C: %s\n%s", code, out)
	}
	eventually(t, 30*time.Second, "the relay's end after a Ctrl-C", func() bool { return forwardRelays(t, srv, "fwd-prod") == "" })

	// Before web's restart, which ends shared with it: the kernel ends web's whole namespace.
	for _, service := range []string{"onhost", "shared"} {
		startForwardTo(t, dir, log, service)
		if out, code := op(t, "/", "curl -s http://127.0.0.1:9000/"); code != 0 || !strings.Contains(out, "hello-fwd") {
			t.Errorf("%s: a connection (%d): %s", service, code, out)
		}
		if out, code := srv(t, "docker restart -t 1 fwd-prod-"+service+"-1"); code != 0 {
			t.Fatalf("%s: restart (%d): %s", service, code, out)
		}
		if code, out := forwardExit(t, log, time.Minute); code != "exit=1" || !strings.Contains(out, "stopped or restarted") {
			t.Errorf("%s: a restart: %s\n%s", service, code, out)
		}
		eventually(t, 30*time.Second, service+": the relay's end after the restart", func() bool { return forwardRelays(t, srv, "fwd-prod") == "" })
	}

	startForwardE2E(t, dir, log)
	if out, code := srv(t, "docker restart fwd-prod-web-1"); code != 0 {
		t.Fatalf("restart (%d): %s", code, out)
	}
	if code, out := forwardExit(t, log, time.Minute); code != "exit=1" || !strings.Contains(out, "stopped or restarted") {
		t.Errorf("a restart: %s\n%s", code, out)
	}
	if got := forwardRelays(t, srv, "fwd-prod"); got != "" {
		t.Errorf("a relay left after the restart: %s", got)
	}
}

// A session cut silently, as a laptop asleep: the relay hears no ping for its quiet time and
// ends, its container with it, and the operator's devopsy says the session is lost.
func TestForwardCutE2E(t *testing.T) {
	dir := project(t, "fwdcut", map[string]string{
		".devopsy/.env":            "DEVOPSY_SERVER=server\n",
		".devopsy/config.yaml":     "project: fwdcut\ndefaults:\n  mode: image\n  release: deploy\nenvironments:\n  prod: {}\n",
		".devopsy/compose.yaml":    "services:\n  web:\n    image: busybox:1.37\n" + forwardWeb,
		".devopsy/commands/deploy": "#!/bin/sh\n## Description: starts the project\nexec devopsy up -d --wait\n",
	})
	if out, code := op(t, dir, "devopsy @prod --release"); code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	log := "/tmp/fwdcut.log"
	startForwardE2E(t, dir, log)
	if got := forwardRelays(t, srv, "fwdcut-prod"); got == "" {
		t.Fatal("no relay running")
	}
	dropSilently(t)
	eventually(t, quiet(remote.QuietBeats, 30*time.Second), "the relay's end after the cut", func() bool { return forwardRelays(t, srv, "fwdcut-prod") == "" })
	if code, out := forwardExit(t, log, 2*time.Minute); code != "exit=255" {
		t.Errorf("a cut session: %s\n%s", code, out)
	}
}

// A project user's forward: its relay goes through the door, which runs it as the
// environment's uid under its own label, and carries connections as the deploy user's does.
func TestDoorForward(t *testing.T) {
	dir := doorProject(t, "doorfwd", "services:\n  web:\n"+doorService+forwardWeb, nil)
	if out, code := op(t, dir, "devopsy @prod --release"); code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	log := "/tmp/doorfwd.log"
	startForwardE2E(t, dir, log)
	forwardConnections(t)
	uid := claimedUID(t, doorRoot, "doorfwd", "prod")
	if got := forwardRelays(t, doorRoot, "doorfwd-prod"); got != uid+":"+uid+" devopsy-doorfwd" {
		t.Errorf("the relay runs as %q, not %s's under the door's label", got, uid)
	}
	op(t, "/", "pkill -INT -f '^devopsy @prod --forward'")
	if code, out := forwardExit(t, log, 30*time.Second); code != "exit=130" {
		t.Errorf("a Ctrl-C: %s\n%s", code, out)
	}
	eventually(t, 30*time.Second, "the relay's end after a Ctrl-C", func() bool { return forwardRelays(t, doorRoot, "doorfwd-prod") == "" })
}
