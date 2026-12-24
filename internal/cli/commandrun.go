package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/vocab"
)

// CommandTargetEnv is the address a project command with `## Needs:` was
// given, for it to pass on: devopsy @"$DEVOPSY_COMMAND_TARGET" ...
const CommandTargetEnv = "DEVOPSY_COMMAND_TARGET"

// commandTargetInternal carries that address from the devopsy that read
// it to the one it execs on the operator's machine, which runs the
// command.
const commandTargetInternal = remote.CommandTargetEnv

// RunsLocallyNote follows, in help, a local command that takes an
// address, whose scope then looks like a remote one's.
const RunsLocallyNote = "(Run: local)"

// CommandRun is where a project command runs, from its `## Run:` and
// `## Needs:` lines.
type CommandRun struct {
	// Run is "" (where it is called: without a target, or on the target
	// with one), "local" (this machine only) or "target" (in a release
	// only).
	Run string
	// Needs is "", "target" or "server": the address a local command
	// takes, which it gets in DEVOPSY_COMMAND_TARGET as typed.
	Needs string
}

// Where is where devopsy is asked to run a project command.
type Where int

const (
	// Bare is local, without an address.
	Bare Where = iota
	// Addressed is local, with an address: a local command that needs one.
	Addressed
	// OnServer is in a release, on a server.
	OnServer
)

// ReadCommandRun reads a command's `## Run:` and `## Needs:` lines.
func ReadCommandRun(path string) (CommandRun, error) {
	c := CommandRun{
		Run:   strings.ToLower(commandHeader(path, "## Run:")),
		Needs: strings.ToLower(commandHeader(path, "## Needs:")),
	}
	if c.Run != "" && c.Run != "local" && c.Run != "target" {
		return CommandRun{}, fmt.Errorf("%s: ## Run: %s is not local or target", path, c.Run)
	}
	if c.Needs != "" && c.Needs != "target" && c.Needs != "server" {
		return CommandRun{}, fmt.Errorf("%s: ## Needs: %s is not target or server", path, c.Needs)
	}
	if c.Needs == "server" && c.Run != "local" {
		return CommandRun{}, fmt.Errorf("%s: ## Needs: server takes ## Run: local: on a server, a command comes from a target's release", path)
	}
	// Needs a target and runs where it is called: on the target.
	if c.Needs == "target" && c.Run == "" {
		c.Run = "target"
	}
	return c, nil
}

// RunsLocal reports whether the command runs on the operator's
// machine when it is given an address.
func (c CommandRun) RunsLocal() bool { return c.Run == "local" && c.Needs != "" }

// Scope is the command's scope in help, like a flag's.
func (c CommandRun) Scope() Scope {
	switch {
	case c.Needs == "server":
		return Server
	case c.Needs == "target", c.Run == "target":
		return Target
	case c.Run == "local":
		return Local
	}
	return LocalOrTarget
}

// AddressScope is the scope of word, a command's first after devopsy, for the address to offer
// it with: Server for what needs only a server, Local for what takes no address, any other
// takes an environment's. A flag listed once for each scope (--upgrade) is the one with an
// address; compose's words and flags, and a command whose lines do not read, are LocalOrTarget.
func AddressScope(projectDir, word string) Scope {
	switch {
	case slices.Contains(ServerScope, word):
		return Server
	case slices.Contains(names(RemoteFlags()), word):
		return Target
	case IsFlag(word):
		return Local
	case projectDir == "" || strings.HasPrefix(word, "-"):
		return LocalOrTarget
	}
	run, err := ReadCommandRun(filepath.Join(projectDir, "commands", word))
	if err != nil {
		return LocalOrTarget
	}
	return run.Scope()
}

// Check refuses the command where its lines say it does not run: typed without the address
// it needs, or with one it takes none of, a usage error (UsageCode).
func (c CommandRun) Check(name, path string, where Where) error {
	typed := func(f *report.Failure) error { return &ExitError{Code: UsageCode, Err: f} }
	switch where {
	case Bare:
		switch {
		case c.Needs != "":
			return typed(&report.Failure{Msg: fmt.Sprintf("%s needs a %s (## Needs: %s in %s)", name, c.Needs, c.Needs, path), Remedies: []report.Remedy{report.Fix("name a " + c.Needs + " before " + name + " " + report.Example(needsExample(c.Needs)))}})
		case c.Run == "target":
			return typed(&report.Failure{Msg: fmt.Sprintf("%s runs only on a target (## Run: target in %s)", name, path), Remedies: []report.Remedy{report.Fix("name a target before " + name + " " + report.Example("@vm1:prod"))}})
		}
	case Addressed:
		if c.Run == "local" && c.Needs == "" {
			return typed(&report.Failure{Msg: fmt.Sprintf("%s runs only %s and takes no address (## Run: local in %s)", name, vocab.Operator.On, path), Remedies: []report.Remedy{report.Fix("", "devopsy "+name)}})
		}
	case OnServer:
		if c.Run == "local" {
			return fmt.Errorf("%s runs only %s (## Run: local in %s), never on a server", name, vocab.Operator.On, path)
		}
	}
	return nil
}

// CheckCommand reads a project command's lines and checks them for where.
func CheckCommand(projectDir, name string, where Where) (CommandRun, error) {
	path := filepath.Join(projectDir, "commands", name)
	c, err := ReadCommandRun(path)
	if err != nil {
		return c, err
	}
	return c, c.Check(name, path, where)
}

// CommandOffered reports whether completion offers a command: without a
// target, or after an address.
func CommandOffered(projectDir, name string, addressed bool) bool {
	c, err := ReadCommandRun(filepath.Join(projectDir, "commands", name))
	if err != nil {
		return false
	}
	if !addressed {
		return c.Check(name, "", Bare) == nil
	}
	return c.RunsLocal() || c.Check(name, "", OnServer) == nil
}

// InRelease reports whether projectDir is a release's .devopsy/, on a
// server: every release has target.env, a checkout never does.
func InRelease(projectDir string) bool {
	f := remote.ReleaseFile(projectDir, remote.TargetEnvFile)
	if f == "" {
		return false
	}
	_, err := os.Stat(f)
	return err == nil
}

// CommandTargetEnviron is environ for the devopsy that runs a local
// command given address.
func CommandTargetEnviron(environ []string, address string) []string {
	return append(environ, commandTargetInternal+"="+address)
}

// needsExample is an address a command that needs one of the kind needs takes: a server's,
// else an environment's.
func needsExample(needs string) string {
	if needs == "server" {
		return "@vm1:"
	}
	return "@vm1:prod"
}
