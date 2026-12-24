//go:build e2e

package e2e

import (
	"strings"
	"testing"
)

// doorProxyUndo gives a door server back its direct way to the lane's mirror and its deploy
// user's Docker config, which has no proxy (TestDoorThroughAProxy).
const doorProxyUndo = `m=$(getent hosts mirror | awk '{print $1; exit}')
if [ -n "$m" ]; then
  while iptables -D OUTPUT -d "$m" -m owner --gid-owner devopsy-door -j REJECT 2>/dev/null; do :; done
  while iptables -D DOCKER-USER -d "$m" -j REJECT 2>/dev/null; do :; done
fi
if [ -e /home/devopsy/.docker/config.json.e2e-proxy ]; then rm -f /home/devopsy/.docker/config.json /home/devopsy/.docker/config.json.e2e-proxy; fi
true`

// A project user's release, its build and its containers reach a registry only the server's
// proxy reaches, once the deploy user's Docker config names that proxy, as the proxy how-to has
// it: a claim's read and copy, a build's FROM and its RUN steps, and the running containers.
// The registry is the lane's mirror by its own address, never Docker Hub's name, which would
// fall back to Docker Hub past the mirror; the proxy runs on the operator, another machine to
// the server. The control: with no proxy named, the same release fails.
func TestDoorThroughAProxy(t *testing.T) {
	const name, proxyLog = "doorproxy", "/var/log/tinyproxy/tinyproxy.log"
	doorUser(t, name)
	ips, code := doorRoot(t, "getent hosts mirror | awk '{print $1; exit}'")
	ip := strings.TrimSpace(ips)
	if code != 0 || ip == "" {
		t.Skipf("no mirror on this lane (%d): %s", code, ips)
	}
	// The proxy by a name only the server's own DNS answers, as an office's is.
	reg, proxy := ip+":5000", "http://operator.example.internal:3128"
	image := reg + "/library/busybox:1.37"
	t.Cleanup(func() {
		doorRoot(t, doorProxyUndo)
		op(t, "/", "pkill -x tinyproxy; true")
	})
	// Its package's own paths: a host with AppArmor's profile of tinyproxy (Ubuntu 26.04, GitHub's
	// runner) holds the one in this container to them.
	if out, code := op(t, "/", `printf 'User tinyproxy\nGroup tinyproxy\nPort 3128\nTimeout 60\nMaxClients 100\nLogLevel Connect\nLogFile "`+proxyLog+`"\n' >/etc/tinyproxy/tinyproxy.conf
rm -f `+proxyLog+`; tinyproxy`); code != 0 {
		t.Fatalf("the proxy (%d): %s", code, out)
	}
	// The door's clients on the host, and every container, its builder among them: Docker's
	// daemon keeps its way to the mirror, for the builder's own image.
	if out, code := doorRoot(t, `set -e
iptables -I OUTPUT 1 -d `+ip+` -m owner --gid-owner devopsy-door -j REJECT
iptables -I DOCKER-USER 1 -d `+ip+` -j REJECT`); code != 0 {
		t.Fatalf("closing the way to the registry (%d): %s", code, out)
	}
	dir := doorProject(t, name, `services:
  web:
    build: .
    user: "${DEVOPSY_UID:?}:${DEVOPSY_UID:?}"
    security_opt: [no-new-privileges]
    command: [sleep, infinity]
  own:
    image: `+image+`
    user: "${DEVOPSY_UID:?}:${DEVOPSY_UID:?}"
    security_opt: [no-new-privileges]
    environment: {HTTP_PROXY: "http://own.example.com:1"}
    volumes: [./mnt/data:/d]
    labels: {devopsy.mnt.owner: user}
    command: [sleep, infinity]
`, map[string]string{
		".devopsy/config.yaml": "project: " + name + "\ndefaults:\n  mode: build\n  release: deploy\n  rollback: deploy\nenvironments:\n  prod: {}\n",
		".devopsy/Dockerfile":  "FROM " + image + "\nRUN wget -q -O /reached http://" + reg + "/v2/ && echo \"$HTTP_PROXY\" >/built\n",
	})
	commitAll(t, dir)
	if out, code := op(t, dir, "devopsy @prod --release 2>&1"); code == 0 || !strings.Contains(out, reg) || !strings.Contains(out, "connection refused") {
		t.Fatalf("the control: a release with no proxy did not fail to reach the registry (%d):\n%s", code, out)
	}
	if out, code := doorRoot(t, `set -e
cd /home/devopsy
[ ! -e .docker/config.json ] || { echo "the deploy user has a Docker config"; exit 1; }
install -d -o devopsy -g devopsy .docker
: >.docker/config.json.e2e-proxy
printf '{"proxies":{"default":{"httpProxy":"`+proxy+`","httpsProxy":"`+proxy+`","noProxy":"localhost,127.0.0.1,::1"}}}' >.docker/config.json
chown devopsy .docker/config.json`); code != 0 {
		t.Fatalf("the deploy user's proxy (%d): %s", code, out)
	}
	if out, code := op(t, dir, "devopsy @prod --release 2>&1"); code != 0 {
		logs, _ := op(t, "/", "tail -20 "+proxyLog)
		t.Fatalf("a release through the proxy (%d):\n%s\nthe proxy's log:\n%s", code, out, logs)
	}
	if out, code := doorAs(t, "devopsy-"+name, "echo x >"+doorSpace+"/mnt/"+name+"-prod/data/f"); code != 0 {
		t.Errorf("the project user no longer reaches its data through the space (%d): %s", code, out)
	}
	if out, _ := doorRoot(t, "docker exec "+name+"-prod-web-1 sh -c 'cat /built; echo $HTTP_PROXY'"); strings.TrimSpace(out) != proxy+"\n"+proxy {
		t.Errorf("a RUN step's proxy, then its container's, want %s twice:\n%s", proxy, out)
	}
	if out, code := doorRoot(t, "docker exec "+name+"-prod-web-1 wget -q -O - http://"+reg+"/v2/"); code != 0 {
		t.Errorf("a container does not reach the registry through the proxy (%d): %s", code, out)
	}
	if out, _ := doorRoot(t, "docker exec "+name+"-prod-own-1 sh -c 'echo $HTTP_PROXY'"); strings.TrimSpace(out) != "http://own.example.com:1" {
		t.Errorf("a service's own proxy lost to the server's: %s", out)
	}
	if logs, code := op(t, "/", "cat "+proxyLog); code != 0 || !strings.Contains(logs, "/v2/library/busybox/manifests/") {
		t.Errorf("the proxy saw no manifest asked (%d):\n%s", code, logs)
	}
}
