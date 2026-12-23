package main

import (
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/hanoii/devopsy-cli/internal/cli"
)

// versions is what --version shows and --version --json prints: a tool that does not answer has
// no key.
type versions struct {
	Devopsy string `json:"devopsy"`
	// MatchOldest is matchFloor.
	MatchOldest string `json:"match_server_version_oldest"`
	Docker      string `json:"docker,omitempty"`
	// DockerServer is the daemon's, equal to Docker or not, none when it does not answer.
	DockerServer string `json:"docker_server,omitempty"`
	Compose      string `json:"compose,omitempty"`
	Buildx       string `json:"buildx,omitempty"`
}

// readVersions asks each tool.
func readVersions() versions {
	v := versions{Devopsy: version, MatchOldest: matchFloor}
	v.Docker, v.DockerServer = dockerVersions()
	if out, err := exec.Command("docker", "compose", "version", "--short").Output(); err == nil {
		v.Compose = strings.TrimSpace(string(out))
	}
	// buildx answers with its module and commit around the version.
	if out, err := exec.Command("docker", "buildx", "version").Output(); err == nil {
		v.Buildx = versionOf(string(out))
	}
	return v
}

// runVersion implements devopsy --version [--json]. Its first line is read by serverRelease and
// install.sh.
func runVersion(args []string) int {
	asJSON := len(args) > 0 && args[0] == "--json"
	if asJSON {
		args = args[1:]
	}
	if len(args) > 0 {
		return usage(nil, cli.UsageError{Flag: "--version", Word: args[0]})
	}
	v := readVersions()
	if asJSON {
		if err := printJSON(os.Stdout, v); err != nil {
			return failErr(err)
		}
		return 0
	}
	fmt.Printf("devopsy %s\n", v.Devopsy)
	fmt.Printf("| --match-server-version: refuses downgrading below %s\n", v.MatchOldest)
	fmt.Println(dockerWords(v.Docker, v.DockerServer))
	for _, t := range []struct{ name, version string }{{"docker compose", v.Compose}, {"docker buildx", v.Buildx}} {
		if t.version == "" {
			fmt.Printf("%s: not available\n", t.name)
		} else {
			fmt.Printf("%s %s\n", t.name, t.version)
		}
	}
	return 0
}

// dockerVersions are the docker client's version and the daemon's, each "" when it does not
// answer: they differ when DOCKER_HOST or a context points elsewhere.
func dockerVersions() (client, server string) {
	// docker version exits 1 without a daemon, but still prints the client.
	out, _ := exec.Command("docker", "version", "--format", "{{.Client.Version}}|{{if .Server}}{{.Server.Version}}{{end}}").Output()
	client, server, _ = strings.Cut(strings.TrimSpace(string(out)), "|")
	return client, server
}

// dockerWords says dockerVersions' two on one line.
func dockerWords(client, server string) string {
	switch {
	case client == "":
		return "docker: not available"
	case server == "":
		return "docker " + client + " (daemon not reachable)"
	case server == client:
		return "docker " + client
	}
	return "docker " + client + " (server " + server + ")"
}
