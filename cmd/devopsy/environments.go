package main

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// runEnvironments implements `devopsy --environments`: the project's
// environments on every server its variables name (remote.Servers), as
// addresses. On one server: devopsy @<server> --environments.
func runEnvironments(cwd string, args []string) int {
	if len(args) > 0 {
		return usage(nil, cli.UsageError{Flag: "--environments", Word: args[0]})
	}
	projectDir, _ := cli.FindProjectDir(cwd)
	if projectDir == "" {
		return fail("--environments: not in a devopsy project (no .devopsy/ in this directory or above)")
	}
	project, err := remote.LoadProject(projectDir)
	if err != nil {
		return failErr(err)
	}
	if project == nil || project.Name == "" {
		return fail("--environments: no project: in " + filepath.Join(projectDir, remote.ConfigFile))
	}

	// The caller's environment, then the project's .env, as for targets.
	env := cli.NewEnv(os.Environ())
	if err := cli.LoadDotenv(env, filepath.Join(projectDir, ".env")); err != nil {
		return failErr(err)
	}
	servers, err := remote.Servers(projectDir, env.Environ())
	if err != nil {
		return failErr(err)
	}
	if len(servers) == 0 {
		return failErr(&report.Failure{Msg: "--environments: no server", Remedies: []report.Remedy{report.Fix("name it before --environments " + report.Example("@vm1:")), report.Fix("set " + remote.ServerVar + ", DEVOPSY_SERVER_<ENVIRONMENT> for one environment, or DEVOPSY_SERVER_<INSTANCE>__<ENVIRONMENT> for one instance's")}})
	}
	return listEnvironments(project, servers)
}

// listEnvironments prints project's environments on each server, as
// addresses.
func listEnvironments(project *remote.Project, servers []string) int {
	code := 0
	for _, server := range servers {
		if err := cmp.Or(remote.ServerError(server), remote.PortError(server)); err != nil {
			report.Fail(err)
			code = 1
			continue
		}
		var out bytes.Buffer
		t := &remote.Target{Host: server, Project: project}
		c, err := remote.Call{Target: t, Script: remote.EnvironmentsScript(t), Stdin: bytes.NewReader(nil), Stdout: &out}.Run(context.Background())
		if err != nil {
			report.Fail(err)
			code = 1
			continue
		}
		if c != 0 {
			code = c
			continue
		}
		if out.Len() == 0 {
			report.Info(fmt.Sprintf("no environments of %s on %s", project.Name, server))
			continue
		}
		var list strings.Builder
		for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
			list.WriteString(server + ":" + line + "\n")
		}
		printServers(t, list.String())
	}
	return code
}
