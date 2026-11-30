package cli

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/compose-spec/compose-go/v2/template"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/uids"
)

// A project loaded: its files, its environment's levels in order, and the env capability.

// loadedProject is a project with its environment loaded.
type loadedProject struct {
	dir, composeFile, dotenvFile string
	// envFile is the file a pending stand-in (DotenvPendingEnv) puts in
	// .env's place, which compose is told to read instead of its own.
	envFile string
	env     *Env
	verbose []string
	// needs are what the env capability said it needs for each variable it did not
	// compute, needsMalformed the line numbers of its needs lines devopsy could not read
	// (readNeeds).
	needs          map[string][]string
	needsMalformed []int
	// fileNames are the envFiles each loaded file is, by its path: a stand-in's its
	// file's.
	fileNames map[string]string
	// secrets are config.yaml's secrets: names.
	secrets []string
	// address is a local command's, when the devopsy that read it gave one.
	address   string
	addressed bool
	// uidRoot and uidOwner are, in a release, the release root its claims are under and the
	// environment's owner (setUIDs).
	uidRoot  string
	uidOwner uids.Owner
}

// newSecrets masks the project's secrets as loaded.
func (p *loadedProject) newSecrets() *Secrets { return NewSecrets(p.env, p.secrets) }

// envFiles are the files a project's environment loads, nearest first, each read where
// it is, or where its stand-in's variable names when that file exists:
//   - .env: a --no-code restore --with-env checks against the snapshot's
//     (DotenvPendingEnv), which compose is then told to read (envFile);
//   - on servers, a child's inherited variables (shared/inherit.env, below its own .env),
//     during a re-sync its pending ones (InheritPendingEnv: the labels the sync reads
//     come from them, when the sync wrote any);
//   - the instance's and the project's .env, shared by their environments: links
//     releases get;
//   - a child's copy of its parent's server's instance and project .env
//     (remote.ParentEnvFile), below what its own server says, during a re-sync its
//     pending copy;
//   - per-target settings, written into each release by `devopsy @target --release` from
//     config.yaml, below .env so a server can override them; during a reload's checks,
//     its imports read again (TargetPendingEnv, PrepareRelease's reload).
//
// The two another server writes (elsewhere: inherit.env and parent.env, their pending forms
// too) set no variable a tool reads from its own environment (remote.ToolVar), whoever wrote
// the file: a parent's DOCKER_CONFIG would run a plugin from its data as this server's user.
var envFiles = []struct {
	name      string
	path      func(projectDir string) string
	pending   func(env *Env) string
	elsewhere bool
}{
	{".env", inProject(".env"), lookupOf(remote.DotenvPendingEnv), false},
	{remote.InheritFile, inProject(remote.InheritFile), lookupOf(remote.InheritPendingEnv), true},
	{"instance.env", inProject("instance.env"), nil, false},
	{"project.env", inProject("project.env"), nil, false},
	{remote.ParentEnvFile, inProject(remote.ParentEnvFile), func(env *Env) string {
		if p, _ := env.Lookup(remote.InheritPendingEnv); p != "" {
			return remote.ParentPendingOf(p)
		}
		return ""
	}, true},
	{remote.TargetEnvFile, func(dir string) string { return remote.ReleaseFile(dir, remote.TargetEnvFile) }, lookupOf(remote.TargetPendingEnv), false},
}

// envFileRank is where the envFiles file of that name stands, 0 the nearest, and one
// that is none below them all.
func envFileRank(name string) int {
	for i, f := range envFiles {
		if f.name == name {
			return i
		}
	}
	return len(envFiles)
}

func inProject(name string) func(string) string {
	return func(dir string) string { return filepath.Join(dir, name) }
}

func lookupOf(name string) func(*Env) string {
	return func(env *Env) string { v, _ := env.Lookup(name); return v }
}

// loadProject finds the project from cwd and loads its environment over the
// caller's.
func loadProject(cwd string, environ []string) (*loadedProject, error) {
	projectDir, err := FindProjectDir(cwd)
	if err != nil {
		return nil, err
	}
	composeFile := filepath.Join(projectDir, "compose.yaml")
	if _, err := os.Stat(composeFile); err != nil {
		return nil, &ExitError{Code: 1, Msg: composeFile + " not found."}
	}

	env := NewEnv(environ)
	// The address of a local command that needs one, from the devopsy
	// that read it: for that command only, never its children.
	address, addressed := env.Lookup(commandTargetInternal)

	env.Unset(commandTargetInternal)
	env.Unset(CommandTargetEnv)
	env.Set("DEVOPSY_PROJECT_DIR", projectDir)
	env.first["DEVOPSY_PROJECT_DIR"] = []EnvDef{{Kind: EnvDevopsy, Source: "where it found " + ProjectDirName + "/", Value: projectDir}}
	verbose := []string{"project " + projectDir}
	dotenvFile := filepath.Join(projectDir, ".env")
	envFile := ""
	fileNames := map[string]string{}
	for _, f := range envFiles {
		file := f.path(projectDir)
		if file == "" {
			continue
		}
		if f.pending != nil {
			if p := f.pending(env); p != "" {
				if _, err := os.Stat(p); err == nil {
					file = p
					if f.name == ".env" {
						envFile = p
					}
				}
			}
		}
		if err := loadDotenv(env, file, f.elsewhere); err != nil {
			return nil, err
		}
		fileNames[file] = f.name
		if _, err := os.Stat(file); err == nil {
			verbose = append(verbose, "loaded "+file)
		}
	}
	// COMPOSE_PROJECT_NAME is always set, so commands and compose agree on
	// it: releases write it into devopsy-target.env (<project>[-<instance>]-<environment>);
	// without a target it is the config's project, else compose's name:, else the
	// directory containing .devopsy (compose would take .devopsy itself).
	project, err := remote.LoadProject(projectDir)
	if err != nil {
		return nil, &ExitError{Code: 1, Msg: err.Error()}
	}
	var secrets []string
	if project != nil {
		secrets = project.Secrets
	}
	if name, _ := env.Lookup("COMPOSE_PROJECT_NAME"); name == "" {
		from := "project: in " + filepath.Join(projectDir, remote.ConfigFile)
		if project != nil && project.Name != "" {
			name = project.Name
		} else {
			from = "name: in " + composeFile
			raw, err := TopLevelName(composeFile)
			if err != nil {
				return nil, err
			}
			if name, err = template.Substitute(raw, env.Lookup); err != nil {
				return nil, &ExitError{Code: 1, Msg: fmt.Sprintf("%s: name: %v", composeFile, err)}
			}
			if name == "" {
				name = filepath.Base(filepath.Dir(projectDir))
				from = "the name of the directory with " + ProjectDirName + "/"
			}
		}
		env.Set("COMPOSE_PROJECT_NAME", NormalizeProjectName(name))
		env.first["COMPOSE_PROJECT_NAME"] = []EnvDef{{Kind: EnvDevopsy, Source: from, Value: NormalizeProjectName(name)}}
	}
	env.Mark("COMPOSE_PROJECT_NAME")
	env.Mark("DEVOPSY_PROJECT_DIR")
	p := &loadedProject{dir: projectDir, composeFile: composeFile, dotenvFile: dotenvFile, envFile: envFile, env: env, verbose: verbose, secrets: secrets, address: address, addressed: addressed, fileNames: fileNames}
	if err := p.setUIDs(cwd, project); err != nil {
		return nil, err
	}
	return p, nil
}

// TraceEnv explains the project's environment as every devopsy command
// gets it, for `devopsy --debug env`: the variables devopsy loads and
// computes (what --env prints), or the ones named, each with every place
// that defines it. The Secrets mask what devopsy never prints.
func TraceEnv(cwd string, environ, names []string) (string, []EnvVar, *Secrets, error) {
	p, err := loadProject(cwd, environ)
	if err != nil {
		return "", nil, nil, err
	}
	if err := p.computeEnv(); err != nil {
		return "", nil, nil, err
	}
	if len(names) == 0 {
		names = p.env.Marked()
	}
	secrets := p.newSecrets()
	var vars []EnvVar
	for _, k := range names {
		defs := p.env.trace(k)
		// Overridden values are secrets like the ones in use.
		for _, d := range defs {
			if secrets.Named(k) {
				secrets.Add(d.Value)
			}
		}
		vars = append(vars, EnvVar{Name: k, Defs: defs})
	}
	return p.dir, vars, secrets, nil
}
