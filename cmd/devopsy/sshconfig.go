package main

import (
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strings"

	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// runSSHConfig implements devopsy @<server> --ssh-config: the blocks remote.SSHConfig suggests
// for ~/.ssh/config on stdout, from ssh -G's answer for the server without the address's login,
// its port kept, and the key files found by name. It never connects, never writes and never
// reads a key. With no key file for a project user, what to do next goes on stderr.
func runSSHConfig(t *remote.Target, args []string) int {
	if len(args) > 0 {
		return usage(t, cli.UsageError{Flag: "--ssh-config", Word: args[0]})
	}
	// ssh -G only reads config; without it the address alone gives the blocks.
	effective, _ := remote.SSHEffective(remote.WithoutUser(t.Host))
	login := operatorLogin()
	user, host, _ := remote.SSHDestination(t.Host)
	var keys []string
	if door.IsProjectUser(user) {
		keys = keyFilesThere(remote.KeyFiles(user, host))
	}
	fmt.Print(remote.SSHConfig(t, effective, login, keys))
	if !door.IsProjectUser(user) || len(keys) > 0 {
		return 0
	}
	deploy := ""
	if login := remote.DefaultLogin(t.Host, effective, login); login != "" {
		deploy = remote.AsUser(t.Host, login)
	}
	report.Say(report.InfoLevel, "no key file for "+user+" in ~/.ssh ("+strings.Join(remote.KeyFiles(user, host), ", ")+"): its Match block is commented out",
		[]string{"a key ssh offers by itself (an agent's, ~/.ssh/id_*) needs no block"}, keyWays(door.ProjectOfUser(user), deploy, false)...)
	return 0
}

// keyFilesThere are the names of those regular files in ~/.ssh, under os.UserHomeDir() where
// --ssh-keys-generate writes, that exist, in their order: looked for, never read.
func keyFilesThere(names []string) []string {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	var there []string
	for _, name := range names {
		if fi, err := os.Stat(filepath.Join(home, ".ssh", name)); err == nil && fi.Mode().IsRegular() {
			there = append(there, name)
		}
	}
	return there
}

// operatorLogin is the operator's own login as ssh reads it, from its passwd entry, never
// $USER (remote.Whoami's), which CI sets to its own names: "" when it has none.
func operatorLogin() string {
	u, err := user.Current()
	if err != nil {
		return ""
	}
	return u.Username
}
