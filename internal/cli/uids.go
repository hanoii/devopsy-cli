package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/compose-spec/compose-go/v2/dotenv"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/uids"
)

// The uids devopsy gives an environment's containers, for its compose files to read
// (`user: "${DEVOPSY_UID:?}:${DEVOPSY_UID:?}"`): its own, and its project's (or
// instance's), shared by the project's environments.
const (
	UIDEnv        = uids.EnvVar
	ProjectUIDEnv = uids.ProjectVar
)

// UIDsDir is the claims directory's name, under a server's release root.
const UIDsDir = uids.DirName

// ClaimUIDs, when set (cmd/devopsy sets it), looks up the claims of a release's environment
// and of its project, and the project's id: through the door for a project user, in one call,
// else in root's claims directory, its waits announced and bounded, with no id. Unset, the
// claims directory is used with unbounded waits.
var ClaimUIDs func(root string, env uids.Owner) (envUID, projectUID uint32, projectID string, err error)

// releaseOwners is the owner of the environment a release at projectDir is of, and the
// release root it sits under, read from where the release is and checked against the
// target lines devopsy wrote into it (never a variable a .env could set): the release's
// base is <root>/<project>/[<instance>/]<environment>.
func releaseOwners(projectDir string) (root string, env uids.Owner, err error) {
	targetFile := remote.ReleaseFile(projectDir, remote.TargetEnvFile)
	data, err := os.ReadFile(targetFile)
	if err != nil {
		return "", env, err
	}
	head, _, _ := strings.Cut(string(data), ImportedMarker)
	lines, err := dotenv.UnmarshalWithLookup(head, nil)
	if err != nil {
		return "", env, fmt.Errorf("%s: %w", targetFile, err)
	}
	env, err = uids.EnvOwner(lines["DEVOPSY_PROJECT"], lines["DEVOPSY_INSTANCE"], lines["DEVOPSY_ENVIRONMENT"])
	if err != nil {
		return "", env, fmt.Errorf("%s: %w", targetFile, err)
	}
	// <base>/releases/<id>/devopsy-target.env
	releases := filepath.Dir(filepath.Dir(targetFile))
	if filepath.Base(releases) != "releases" {
		return "", env, fmt.Errorf("%s: not in a release's directory", targetFile)
	}
	base := filepath.Dir(releases)
	place := filepath.Join(env.Project, env.Instance, env.Env)
	root, ok := strings.CutSuffix(base, string(filepath.Separator)+place)
	if !ok || root == "" {
		return "", env, fmt.Errorf("%s: the release is at %s, not at <root>/%s its target names", targetFile, base, place)
	}
	return root, env, nil
}

// setUIDs sets the two uids, and in a project user's release its project id (ProjectIDEnv). In
// a release, the server's claims give them, over every layer and the caller's own value: a uid
// and an id are devopsy's, never a variable's. Without a target
// they are the plain hashes, under the caller's and the .env's: on a developer's machine
// an override (a bind mount the developer edits, rootless Docker) is theirs to make.
func (p *loadedProject) setUIDs(cwd string, project *remote.Project) error {
	if InRelease(p.dir) {
		root, envOwner, err := releaseOwners(p.dir)
		if err != nil {
			return exitOf(fmt.Errorf("the uids of this release: %w", err))
		}
		// One claims directory per server: a project directory linked to another disk resolves
		// under that disk, so the configured release root wins when the release, as it was
		// reached (cwd, never resolved), is under it.
		if r, err := remote.ReleaseSettings(); err == nil && strings.HasPrefix(filepath.Clean(cwd), strings.TrimRight(r.Root, "/")+"/") {
			root = r.Root
		}
		claim := ClaimUIDs
		if claim == nil {
			claim = func(root string, env uids.Owner) (uint32, uint32, string, error) {
				e, p, err := uids.StoreAt(root).LookupPair(env)
				return e, p, "", err
			}
		}
		envUID, projectUID, id, err := claim(root, envOwner)
		if err != nil {
			return exitOf(fmt.Errorf("the uids of %s: %w", envOwner.String(), err))
		}
		p.uidRoot, p.uidOwner = root, envOwner
		from := "its claim under " + filepath.Join(root, UIDsDir)
		p.forceVar(UIDEnv, strconv.FormatUint(uint64(envUID), 10), from)
		p.forceVar(ProjectUIDEnv, strconv.FormatUint(uint64(projectUID), 10), from)
		if id != "" {
			p.forceVar(ProjectIDEnv, id, "the door's record of the project user")
		}
		return nil
	}
	name, _ := p.env.Lookup("COMPOSE_PROJECT_NAME")
	committed, from := name, "the hash of the local compose name"
	if project != nil && project.CommittedName != "" {
		committed, from = project.CommittedName, "the hash of project: in "+filepath.Join(p.dir, remote.ConfigFile)
	}
	p.defaultVar(UIDEnv, strconv.FormatUint(uint64(uids.HashIn(uids.EnvDomain, "env:"+name)), 10), "the hash of the local compose name")
	p.defaultVar(ProjectUIDEnv, strconv.FormatUint(uint64(uids.HashIn(uids.ProjectDomain, "project:"+committed)), 10), from)
	return nil
}

// ProjectIDEnv is a project user's project id in a release, as the server's door keeps it.
const ProjectIDEnv = "DEVOPSY_PROJECT_ID"

// forceVar sets k to v over every layer, the caller's included.
func (p *loadedProject) forceVar(k, v, from string) {
	p.env.Set(k, v)
	p.env.first[k] = []EnvDef{{Kind: EnvDevopsy, Source: from, Value: v}}
	p.env.Mark(k)
}

// defaultVar sets k to v unless the caller or a .env set it.
func (p *loadedProject) defaultVar(k, v, from string) {
	if _, ok := p.env.Lookup(k); !ok {
		p.env.Set(k, v)
		p.env.first[k] = []EnvDef{{Kind: EnvDevopsy, Source: from, Value: v}}
	} else {
		p.env.defs[k] = append(p.env.defs[k], EnvDef{Kind: EnvDevopsy, Source: from, Value: v})
	}
	p.env.Mark(k)
}

// ReadsUIDs says whether names, the variables a project's compose files read
// (ComposeVariables), hold either uid: a release of it then needs a server's devopsy that
// gives them (remote.UIDsFeature).
func ReadsUIDs(names []string) bool {
	return slices.Contains(names, UIDEnv) || slices.Contains(names, ProjectUIDEnv)
}

// ProjectNeeds are the named features a release of the project at projectDir (its .devopsy/)
// needs of the server's devopsy for what the project reads or writes, never found in a
// script's text (remote.Call's AlsoNeeds): the uids when names, the variables its compose
// files read (ComposeVariables), hold one (ReadsUIDs), and instances: as a map when the
// config.yaml it carries writes one (remote.InstancesMap). The one list for every session
// of a release that checks them, so a need added reaches them all.
func ProjectNeeds(projectDir string, names []string) ([]string, error) {
	var needs []string
	if ReadsUIDs(names) {
		needs = append(needs, remote.UIDsFeature)
	}
	mapped, err := remote.InstancesMap(projectDir)
	if err != nil {
		return nil, err
	}
	if mapped {
		needs = append(needs, remote.InstanceEnvFeature)
	}
	return needs, nil
}

// LoadedUIDs are the two uids the load of the project at cwd gives (setUIDs), read with
// nothing else of it run (no env capability).
func LoadedUIDs(cwd string, environ []string) (env, project string, err error) {
	p, err := loadProject(cwd, environ)
	if err != nil {
		return "", "", err
	}
	env, _ = p.env.Lookup(UIDEnv)
	project, _ = p.env.Lookup(ProjectUIDEnv)
	return env, project, nil
}
