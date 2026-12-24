package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// The proxy of a server whose only way out is one: the default of the proxies its deploy user's
// Docker client is given (the proxy how-to), read by the door for its project users and by
// --server-info. The deploy user's file alone, never a project user's: whoever names the proxy
// sees, and can answer, every registry the door asks.

// proxyKeys are the keys config.json gives a proxy by, as Docker's client reads them, each with
// the variable it stands for, which Docker sets in both cases; an address's is true, a list of
// hosts' false.
var proxyKeys = []struct {
	key, name string
	address   bool
}{
	{"httpProxy", "HTTP_PROXY", true},
	{"httpsProxy", "HTTPS_PROXY", true},
	{"noProxy", "NO_PROXY", false},
	{"ftpProxy", "FTP_PROXY", true},
	{"allProxy", "ALL_PROXY", true},
}

// dockerProxy is one of config.json's proxies: its proxyKeys that are set, and no other key.
type dockerProxy map[string]string

// set says whether p names a proxy: a noProxy alone sends nothing anywhere.
func (p dockerProxy) set() bool {
	for _, k := range proxyKeys {
		if k.address && p[k.key] != "" {
			return true
		}
	}
	return false
}

// env is p as the variables a program reads, NAME=value, in both cases as Docker gives them:
// curl and git read http_proxy in lower case alone.
func (p dockerProxy) env() []string {
	var env []string
	for _, k := range proxyKeys {
		if v := p[k.key]; v != "" {
			env = append(env, k.name+"="+v, strings.ToLower(k.name)+"="+v)
		}
	}
	return env
}

// buildkitOptPrefix starts an option of buildx's docker-container driver that sets a variable
// of the builder's container.
const buildkitOptPrefix = "env."

// driverOpts is p as options of buildx's docker-container driver, as buildx records them.
func (p dockerProxy) driverOpts() map[string]string {
	opts := map[string]string{}
	for _, kv := range p.env() {
		name, v, _ := strings.Cut(kv, "=")
		opts[buildkitOptPrefix+name] = v
	}
	return opts
}

// driverArgs is p as buildx create's flags, each option quoted as one field: buildx splits an
// option on its commas, and noProxy is a list with them.
func (p dockerProxy) driverArgs() []string {
	var args []string
	for _, kv := range p.env() {
		args = append(args, "--driver-opt", `"`+strings.ReplaceAll(buildkitOptPrefix+kv, `"`, `""`)+`"`)
	}
	return args
}

// dockerProxies are the proxies config.json in dir gives its Docker client, by the daemon each is
// for ("default" for any), and nothing else of the file; none when it is missing or blank, which
// Docker's client takes as no config.
func dockerProxies(dir string) (map[string]dockerProxy, error) {
	file := filepath.Join(dir, "config.json")
	data, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// A struct, as Docker's own: its keys are read in any case.
	var c struct {
		Proxies map[string]struct {
			HTTPProxy, HTTPSProxy, NoProxy, FTPProxy, AllProxy string
		}
	}
	// Decoded as Docker does, so a file it takes is one here. The errors never hold json's own
	// words, which can be a value of the file's.
	switch err := json.NewDecoder(bytes.NewReader(data)).Decode(&c); {
	case err == nil:
	case errors.Is(err, io.EOF):
		return nil, nil
	case errors.As(err, new(*json.UnmarshalTypeError)):
		return nil, fmt.Errorf("%s: proxies, or a value in it, is not of the type Docker reads", file)
	default:
		return nil, fmt.Errorf("%s is not JSON", file)
	}
	proxies := map[string]dockerProxy{}
	for daemon, p := range c.Proxies {
		proxies[daemon] = dockerProxy{}
		for key, v := range map[string]string{"httpProxy": p.HTTPProxy, "httpsProxy": p.HTTPSProxy, "noProxy": p.NoProxy, "ftpProxy": p.FTPProxy, "allProxy": p.AllProxy} {
			if v != "" {
				proxies[daemon][key] = v
			}
		}
	}
	return proxies, nil
}

// serverProxy is the proxy the door gives what it runs for its project users, nil for none: the
// default of the proxies in the Docker config of home, the deploy user's. One whose address
// holds a login is refused, with none of its value said: every container that gets it shows it
// to its project user. Any @ is one, since an address that does not parse may hold one too.
func serverProxy(home string) (dockerProxy, error) {
	dir := filepath.Join(home, ".docker")
	proxies, err := dockerProxies(dir)
	if err != nil {
		return nil, err
	}
	p := proxies["default"]
	if !p.set() {
		return nil, nil
	}
	for _, k := range proxyKeys {
		if k.address && strings.Contains(p[k.key], "@") {
			return nil, fmt.Errorf("%s: proxies.default.%s has a login (the part before @), which every project user could read in its containers: remove the login", filepath.Join(dir, "config.json"), k.key)
		}
	}
	return p, nil
}

// noLogin is a proxy's address with its login, if it has one, masked.
func noLogin(address string) string {
	at := strings.LastIndex(address, "@")
	if at < 0 {
		return address
	}
	scheme := ""
	if i := strings.Index(address, "://"); i >= 0 && i < at {
		scheme = address[:i+3]
	}
	return scheme + "***" + address[at:]
}
