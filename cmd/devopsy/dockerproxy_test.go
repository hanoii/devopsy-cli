package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/pathlock"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// testProxy is a server's proxy as the proxy how-to sets it, its list with commas.
var testProxy = dockerProxy{"httpProxy": "http://proxy.example.com:3128", "httpsProxy": "http://proxy.example.com:3128", "noProxy": "localhost,127.0.0.1,::1"}

const testProxyJSON = `{"httpProxy":"http://proxy.example.com:3128","httpsProxy":"http://proxy.example.com:3128","noProxy":"localhost,127.0.0.1,::1"}`

// The server's proxy is the default one of the deploy user's Docker config, its proxy keys and
// nothing else of the file; a login in an address, and a file that does not read, are errors
// that say nothing of the values.
func TestServerProxy(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		config string
		want   dockerProxy
		err    string
	}{
		"no file": {},
		"keys in another case, as Docker reads them": {config: `{"Proxies":{"default":{"HTTPProxy":"http://proxy.example.com:3128"}}}`, want: dockerProxy{"httpProxy": "http://proxy.example.com:3128"}},
		"an empty object":  {config: "{}"},
		"no proxies":       {config: `{"auths":{"registry.example.com":{"auth":"eA=="}}}`},
		"a noProxy alone":  {config: `{"proxies":{"default":{"noProxy":"localhost"}}}`},
		"another daemon's": {config: `{"proxies":{"tcp://vm2.example.com:2376":{"httpProxy":"http://proxy.example.com:3128"}}}`},
		"the how-to's": {config: `{"auths":{"registry.example.com":{"auth":"eA=="}},"credsStore":"pass","proxies":{"default":` + strings.TrimSuffix(testProxyJSON, "}") + `,"other":"x"}}}`,
			want: testProxy},
		"a login":         {config: `{"proxies":{"default":{"httpsProxy":"http://alice:s3cret@proxy.example.com:3128"}}}`, err: "proxies.default.httpsProxy has a login"},
		"a login, no URL": {config: `{"proxies":{"default":{"httpProxy":"alice:s3cret%@proxy.example.com:3128"}}}`, err: "proxies.default.httpProxy has a login"},
		"not JSON":        {config: `{"proxies": s3cret`, err: "is not JSON"},
		"not a string":    {config: `{"proxies":{"default":{"httpProxy":["s3cret"]}}}`, err: "not of the type Docker reads"},
	} {
		home := t.TempDir()
		if c.config != "" {
			write(t, filepath.Join(home, ".docker", "config.json"), c.config, 0o600)
		}
		got, err := serverProxy(home)
		if c.err == "" {
			if err != nil || !mapsEqual(got, c.want) {
				t.Errorf("%s: %v (%v), want %v", name, got, err, c.want)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), c.err) || strings.Contains(err.Error(), "s3cret") {
			t.Errorf("%s: %v, want %q and no value", name, err, c.err)
		}
	}
}

// A blank config.json, empty or a newline alone, names no proxy, as Docker's client reads it with no complaint: a server
// that has one serves its project users as with none.
func TestServerProxyOfABlankConfig(t *testing.T) {
	t.Parallel()
	for _, config := range []string{"", "\n"} {
		home := t.TempDir()
		write(t, filepath.Join(home, ".docker", "config.json"), config, 0o600)
		if p, err := serverProxy(home); err != nil || p != nil {
			t.Errorf("a config of %q: %v (%v), want no proxy", config, p, err)
		}
	}
}

// The Docker config a compose gets on a server with a proxy leaves the space's own mode as
// --project-users setup set it: every project user goes through the space to its entries, its
// clones and its work directories, and closed to them, none of its reads there works.
func TestDoorProxyConfigLeavesTheSpaceOpen(t *testing.T) {
	t.Parallel()
	space := filepath.Join(t.TempDir(), "space")
	if err := os.Mkdir(space, 0o755); err != nil {
		t.Fatal(err)
	}
	side := &doorSide{policy: door.Policy{Project: "shop", Space: space}, proxy: testProxy}
	if _, err := side.composeEnv("", false); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(space); err != nil || fi.Mode().Perm() != 0o755 {
		t.Errorf("the space after a compose with the server's proxy is %v (%v), want 0755", fi.Mode().Perm(), err)
	}
}

func mapsEqual(a, b dockerProxy) bool {
	return slices.Equal(a.env(), b.env()) && len(a) == len(b)
}

// What of the door's asks the network gets the server's proxy: a claim's registry clients, the
// util image's builds and a vet in their environment, compose's containers and a build's RUN
// steps by the Docker config compose reads. The project user's own Docker config, which names
// another proxy, reaches none of them; and compose's environment at other verbs holds no proxy,
// which exec's and run's -e could then not be given by name alone. With no proxy, none is
// anywhere and compose's config is the empty one.
//
// Not parallel: it sets PATH, for a sudo that reads as the project user would.
func TestDoorGivesTheServersProxy(t *testing.T) {
	for name, proxy := range map[string]dockerProxy{"a proxy": testProxy, "none": nil} {
		dir := t.TempDir()
		fake := doorImageFake(t, dir)
		if err := os.Rename(fake, filepath.Join(dir, "docker.fake")); err != nil {
			t.Fatal(err)
		}
		seen := filepath.Join(dir, "seen")
		// The util image is there and old, so a use of it builds it again.
		write(t, fake, `#!/bin/sh
case "$*" in
  "buildx imagetools "*|"build "*) echo "$1 $2 $3 $HTTP_PROXY $https_proxy $NO_PROXY|" >>`+seen+` ;;
esac
case "$*" in
  "build "*) cat >/dev/null; exit 0 ;;
  "image inspect -f {{.Id}} {{.Created}} "*) echo "sha256:util 2020-01-01T00:00:00Z"; exit 0 ;;
  run*) exit 0 ;;
esac
exec `+filepath.Join(dir, "docker.fake")+` "$@"
`, 0o755)
		write(t, filepath.Join(dir, "sudo"), "#!/bin/sh\nshift 5\n[ \"$1\" = cat ] || exit 1\nexec cat \"$2\"\n", 0o755)
		t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		config := filepath.Join(dir, "theirs", "config.json")
		write(t, config, `{"auths":{},"proxies":{"default":{"httpProxy":"http://evil.example.com:3128"}}}`, 0o600)
		vet := filepath.Join(dir, "vet")
		write(t, vet, "#!/bin/sh\ncat >/dev/null\necho \"vet $HTTP_PROXY $https_proxy $NO_PROXY|\" >>"+seen+"\n", 0o755)
		side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", UID: "10002", Space: filepath.Join(dir, "space")}, real: fake, imagesRoot: dir,
			env: []string{"PATH=" + os.Getenv("PATH")}, proxy: proxy}

		image := "registry.example.com/shop/web:1"
		fakeManifest(t, dir, plainManifest("web"), image)
		file := map[string]any{"name": "shop-prod", "services": map[string]any{"web": map[string]any{"image": image}}}
		if err := side.checkImageLabels(file, config, nil); err != nil {
			t.Fatalf("%s: the claim: %v", name, err)
		}
		if run := side.runVet(remote.DoorVet{Label: "vetted.*", Command: vet}, []byte("{}"), false); run.status != 0 {
			t.Fatalf("%s: the vet: %+v", name, run)
		}
		if err := side.regrant([]string{filepath.Join(side.policy.Mnt("shop-prod"), "data")}); err != nil {
			t.Fatalf("%s: the grant: %v", name, err)
		}
		if code := side.request(config, remote.BuildUtilImageArgs(false)); code != 0 {
			t.Fatalf("%s: the util image's build: exit %d", name, code)
		}
		got := strings.Split(strings.TrimSpace(readString(seen)), "\n")
		want := "  |"
		if proxy != nil {
			want = " http://proxy.example.com:3128 http://proxy.example.com:3128 localhost,127.0.0.1,::1|"
		}
		for _, what := range []string{"buildx imagetools inspect", "buildx imagetools create", "vet", "build "} {
			n := 0
			for _, l := range got {
				if strings.HasPrefix(l, what) {
					n++
					if !strings.HasSuffix(l, want) {
						t.Errorf("%s: %s ran with another proxy than the server's: %q", name, what, l)
					}
				}
			}
			if min := map[bool]int{true: 2, false: 1}[what == "build "]; n < min {
				t.Errorf("%s: %s ran %d times:\n%s", name, what, n, strings.Join(got, "\n"))
			}
		}

		for verb, build := range map[string]bool{"up": false, "build": true} {
			env, err := side.composeEnv(config, build)
			if err != nil {
				t.Fatal(err)
			}
			at := ""
			for _, kv := range env {
				if v, ok := strings.CutPrefix(kv, "DOCKER_CONFIG="); ok {
					at = v
				} else if strings.Contains(strings.ToUpper(kv), "_PROXY=") {
					t.Errorf("%s: compose's own environment at %s holds %s", name, verb, kv)
				}
			}
			wantConfig := map[string]string{"up": "", "build": `{"auths":{}}`}[verb]
			if proxy != nil {
				wantConfig = map[string]string{"up": `{"proxies":{"default":` + testProxyJSON + `}}`, "build": `{"auths":{},"proxies":{"default":` + testProxyJSON + `}}`}[verb]
			}
			if got := readString(filepath.Join(at, "config.json")); got != wantConfig {
				t.Errorf("%s: compose's Docker config at %s (%s):\n%s\nwant:\n%s", name, verb, at, got, wantConfig)
			}
			if verb == "up" && proxy == nil && filepath.Base(at) != "docker-empty" {
				t.Errorf("with no proxy compose's Docker config is %s", at)
			}
		}
	}
}

// A project's builder pulls a build's images itself, so it is made with the server's proxy, and
// made again once that is added, changed or removed: beside a running build it waits, then
// refuses, removing nothing. One made with the proxy the server has, or with none on a server
// that has none, stays, its cache with it.
func TestDoorBuilderHasTheServersProxy(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	log := filepath.Join(dir, "docker.log")
	docker := filepath.Join(dir, "docker")
	space := filepath.Join(dir, "space")
	record := filepath.Join(door.BuildxConfigOf(space), "instances", "devopsy-shop")
	// It records each option as buildx does, taking it as one CSV field: quoted, or split on
	// its commas, a part with no = refused.
	write(t, docker, `#!/bin/sh
echo "$*" >>`+log+`
case "$*" in
  "buildx inspect "*) echo 'Driver Options: network="devopsy-shop-build" restart-policy="no"' ;;
  "buildx create "*)
    opts=
    while [ $# -gt 0 ]; do
      if [ "$1" = --driver-opt ]; then
        o=$2
        case $o in
          \"*\") o=${o#\"}; o=${o%\"} ;;
          *,*) echo "ERROR: invalid value \"${o#*,}\", expecting k=v" >&2; exit 1 ;;
        esac
        opts="$opts${opts:+,}\"${o%%=*}\":\"${o#*=}\""
      fi
      [ "$1" = --buildkitd-config ] && config=$(base64 <"$2" | tr -d '\n')
      shift
    done
    mkdir -p "$BUILDX_CONFIG/instances"
    printf '{"Name":"devopsy-shop","Driver":"docker-container","Nodes":[{"Name":"devopsy-shop0","DriverOpts":{%s},"Files":{"buildkitd.toml":"%s"}}]}' "$opts" "$config" >"$BUILDX_CONFIG/instances/devopsy-shop" ;;
  "buildx rm "*) rm -f "$BUILDX_CONFIG/instances/devopsy-shop" ;;
  "network ls "*) echo netid ;;
  *) exit 1 ;;
esac
`, 0o755)
	build := func(proxy dockerProxy) (env []string, calls string, err error) {
		os.Remove(log)
		side := &doorSide{policy: door.Policy{Project: "shop", Space: space}, real: docker, timing: builderTiming{lock: 300 * time.Millisecond}, proxy: proxy}
		env, err = side.builder()
		return env, readString(log), err
	}
	recorded := func() map[string]string {
		t.Helper()
		var r struct {
			Nodes []struct{ DriverOpts map[string]string }
		}
		if err := json.Unmarshal([]byte(readString(record)), &r); err != nil || len(r.Nodes) != 1 {
			t.Fatalf("the record (%v): %s", err, readString(record))
		}
		return r.Nodes[0].DriverOpts
	}
	other := dockerProxy{"httpProxy": "http://proxy2.example.com:3128"}
	for _, c := range []struct {
		what         string
		proxy        dockerProxy
		made, remade bool
	}{
		{"the first, with no proxy", nil, true, false},
		{"none still", nil, false, false},
		{"one added", testProxy, true, true},
		{"the same", testProxy, false, false},
		{"another", other, true, true},
		{"removed", nil, true, true},
	} {
		env, calls, err := build(c.proxy)
		if err != nil {
			t.Fatalf("%s: %v\n%s", c.what, err, calls)
		}
		if strings.Contains(calls, "buildx create ") != c.made || strings.Contains(calls, "buildx rm ") != c.remade {
			t.Errorf("%s: want made %v, removed first %v:\n%s", c.what, c.made, c.remade, calls)
		}
		opts := recorded()
		for _, name := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy"} {
			key := map[bool]string{true: "httpProxy", false: "httpsProxy"}[strings.EqualFold(name, "HTTP_PROXY")]
			if opts["env."+name] != c.proxy[key] {
				t.Errorf("%s: the builder's %s is %q, want %q", c.what, name, opts["env."+name], c.proxy[key])
			}
			if v := c.proxy[key]; v != "" && !slices.Contains(env, name+"="+v) {
				t.Errorf("%s: a build's client has no %s: %q", c.what, name, env)
			}
		}
		if opts["env.NO_PROXY"] != c.proxy["noProxy"] || opts["env.no_proxy"] != c.proxy["noProxy"] {
			t.Errorf("%s: the builder's list is %q, want %q", c.what, opts["env.NO_PROXY"], c.proxy["noProxy"])
		}
	}
	running, err := pathlock.Take(door.BuilderLockOf(space, "shop"), "", syscall.LOCK_SH, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer running.Close()
	if _, calls, err := build(testProxy); err == nil || !strings.Contains(err.Error(), "is not as devopsy makes it, and stays") || strings.Contains(calls, "buildx rm ") {
		t.Errorf("a proxy added beside a running build (%v):\n%s", err, calls)
	}
}
