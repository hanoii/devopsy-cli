package cli

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/compose-spec/compose-go/v2/dotenv"

	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/shutdown"
)

// Labels for sharing facts between projects on a host, read like
// devopsy.shell: a role is a slot only one compose project per host holds
// (devopsy-template-traefik's is proxy); exports are facts on a project's running
// containers; imports copy one into a release's target.env.
const (
	RoleLabel    = "devopsy.role"
	ExportPrefix = "devopsy.export."
	ImportPrefix = "devopsy.import."
)

// PrepareReleaseFlag is the hidden flag the release script runs in a new
// release, before it becomes current.
const PrepareReleaseFlag = "--prepare-release"

var (
	// roleName is a role or a compose project name: imports split on "/".
	roleName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
	varName  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// Container is a running container: its compose project and labels.
type Container struct {
	ID      string
	Project string
	Labels  map[string]string
}

// Name is the container's compose project, or says it has none.
func (c Container) Name() string {
	if c.Project != "" {
		return c.Project
	}
	id := c.ID
	if len(id) > 12 {
		id = id[:12]
	}
	return "a container not started by compose (" + id + ")"
}

// Host is a snapshot of the running containers, so one lookup sees one
// state of the host.
type Host []Container

// Running lists the host's running containers, through the local docker;
// replaceable in tests.
var Running = func() (Host, error) {
	out, err := exec.Command("docker", "ps", "-q", "--no-trunc").Output()
	if err != nil {
		return nil, fmt.Errorf("docker ps: %w", err)
	}
	ids := strings.Fields(string(out))
	if len(ids) == 0 {
		return nil, nil
	}
	out, err = exec.Command("docker", append([]string{"inspect", "--format", "{{.Id}} {{json .Config.Labels}}"}, ids...)...).Output()
	if err != nil {
		return nil, fmt.Errorf("docker inspect: %w", err)
	}
	return parseInspect(out)
}

// parseInspect reads lines of "<id> <labels as JSON>" (null without labels).
func parseInspect(out []byte) (Host, error) {
	var host Host
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		id, data, _ := strings.Cut(line, " ")
		var labels map[string]string
		if err := json.Unmarshal([]byte(data), &labels); err != nil {
			return nil, fmt.Errorf("docker inspect: %w", err)
		}
		if labels == nil {
			labels = map[string]string{}
		}
		host = append(host, Container{ID: id, Project: labels["com.docker.compose.project"], Labels: labels})
	}
	return host, nil
}

// Holders are the containers holding role.
func (h Host) Holders(role string) Host {
	var out Host
	for _, c := range h {
		if c.Labels[RoleLabel] == role {
			out = append(out, c)
		}
	}
	return out
}

// Project are the containers of a compose project.
func (h Host) Project(name string) Host {
	var out Host
	for _, c := range h {
		if c.Project == name && name != "" {
			out = append(out, c)
		}
	}
	return out
}

// Projects are the compose projects running, sorted.
func (h Host) Projects() []string {
	seen := map[string]bool{}
	for _, c := range h {
		if c.Project != "" {
			seen[c.Project] = true
		}
	}
	return sortedKeys(seen)
}

// Import is a devopsy.import.<Var>=<Source>/<Key>[?] label.
type Import struct {
	Var, Source, Key string
	Optional         bool
}

func (i Import) String() string {
	s := ImportPrefix + i.Var + "=" + i.Source + "/" + i.Key
	if i.Optional {
		s += "?"
	}
	return s
}

// ProjectRoles reads the project's role and imports from its compose files
// (projectDir is its .devopsy/), raw: they must not depend on the
// environment. It also refuses a shutdown priority that is no number, which a
// server's shutdown would read as 0.
func ProjectRoles(projectDir string) (role string, imports []Import, err error) {
	labels, err := DevopsyLabels(projectDir)
	if err != nil {
		return "", nil, err
	}
	services := make([]string, 0, len(labels))
	for s := range labels {
		services = append(services, s)
	}
	sort.Strings(services)
	byVar := map[string]Import{}
	for _, service := range services {
		keys := make([]string, 0, len(labels[service]))
		for k := range labels[service] {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			v := labels[service][k]
			switch {
			case k == RoleLabel:
				if !roleName.MatchString(v) {
					return "", nil, report.Refused(fmt.Errorf("%s: %s=%s: a role is lowercase letters, digits, - and _", service, k, v))
				}
				if role != "" && role != v {
					return "", nil, report.Refused(fmt.Errorf("two roles, %s and %s: a project holds one", role, v))
				}
				role = v
			case strings.HasPrefix(k, ImportPrefix):
				imp, err := parseImport(strings.TrimPrefix(k, ImportPrefix), v)
				if err != nil {
					return "", nil, report.Refused(fmt.Errorf("%s: %s=%s: %w", service, k, v, err))
				}
				if prev, ok := byVar[imp.Var]; ok && prev != imp {
					return "", nil, report.Refused(fmt.Errorf("%s is imported twice: %s and %s", imp.Var, prev, imp))
				}
				byVar[imp.Var] = imp
			case k == shutdown.PriorityLabel:
				if _, err := shutdown.ParsePriority(v); err != nil {
					return "", nil, report.Refused(fmt.Errorf("%s: %s=%s: %w", service, k, v, err))
				}
			}
		}
	}
	for _, imp := range byVar {
		imports = append(imports, imp)
	}
	sort.Slice(imports, func(a, b int) bool { return imports[a].Var < imports[b].Var })
	return role, imports, nil
}

func parseImport(name, value string) (Import, error) {
	imp := Import{Var: name}
	value, imp.Optional = strings.CutSuffix(value, "?")
	source, key, ok := strings.Cut(value, "/")
	imp.Source, imp.Key = source, key
	switch {
	case !varName.MatchString(name):
		return imp, fmt.Errorf("%q is not a variable name", name)
	case !ok || !roleName.MatchString(source) || !varName.MatchString(key):
		return imp, fmt.Errorf("want <role or compose project>/<KEY>, optionally ending in ?")
	}
	return imp, nil
}

// Exporter is who an import reads from, and what it found.
type Exporter struct {
	// Project is the compose project exporting, "" when none runs.
	Project string
	// Value is the export, when Found.
	Value string
	Found bool
}

// Resolve finds what imp reads on host: the compose project holding the
// role named by its source, else the compose project of that name; then
// the export on its running containers. Containers of one project exporting
// different values are an error.
func (h Host) Resolve(imp Import) (Exporter, error) {
	var e Exporter
	holders := h.Holders(imp.Source)
	projects := map[string]bool{}
	for _, c := range holders {
		projects[c.Name()] = true
	}
	var list Host
	switch len(projects) {
	case 0:
		list = h.Project(imp.Source)
	case 1:
		if holders[0].Project == "" {
			list = holders
		} else {
			list = h.Project(holders[0].Project)
		}
	default:
		return e, report.Refused(fmt.Errorf("role %s is held by several: %s", imp.Source, strings.Join(sortedKeys(projects), ", ")))
	}
	if len(list) == 0 {
		return e, nil
	}
	e.Project = list[0].Name()
	for _, c := range list {
		v, ok := c.Labels[ExportPrefix+imp.Key]
		if !ok {
			continue
		}
		if e.Found && v != e.Value {
			return e, report.Refused(fmt.Errorf("%s exports %s twice, %q and %q", e.Project, imp.Key, e.Value, v))
		}
		e.Value, e.Found = v, true
	}
	return e, nil
}

// Why says why e has no value for imp.
func (e Exporter) Why(imp Import) string {
	if e.Project == "" {
		return fmt.Sprintf("no running container has %s=%s, and no compose project %s is running", RoleLabel, imp.Source, imp.Source)
	}
	return e.Project + " does not export " + imp.Key
}

// Fix says what gives imp a source, for the reason Why says.
func (e Exporter) Fix(imp Import) string {
	if e.Project == "" {
		return fmt.Sprintf("release or start the compose project holding %s=%s, or named %s", RoleLabel, imp.Source, imp.Source)
	}
	return fmt.Sprintf("export %s from %s (%s%s)", imp.Key, e.Project, ExportPrefix, imp.Key)
}

// checkValue refuses what cannot be a variable's value on one line.
func checkValue(v string) error {
	for _, r := range v {
		if unicode.IsControl(r) {
			return fmt.Errorf("the exported value has control characters or newlines: %q", v)
		}
	}
	return nil
}

// Progress shows what PrepareRelease is waiting for, as it happens.
var Progress = func(string) {}

// WaitForExporters is how long a release waits for an import's source to
// run, as while the proxy restarts.
var WaitForExporters = 30 * time.Second

func sortedKeys(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// PrepareRelease implements the hidden `devopsy --prepare-release
// [reload]`, run by the release script in a new release (with shared/
// linked) before it becomes current: it checks the project's role is free
// on this host, and writes its imports into the release's target.env,
// unless the release's environment already sets them (even empty). With
// reload, in the current release before a reload: its imports read again,
// a value it imported counting as unset, written with its own lines into
// TargetReloadFile, which the reload's checks read in its place and which
// replaces it once they pass. It returns what to tell the person
// releasing, and the role the release takes, which nothing running held
// (none for a reload).
func PrepareRelease(cwd string, environ []string, reload bool) (said []string, taken string, err error) {
	p, err := loadProject(cwd, environ)
	if err != nil {
		return nil, "", err
	}
	targetEnv := remote.ReleaseFile(p.dir, remote.TargetEnvFile)
	if _, err := os.Stat(targetEnv); err != nil {
		return nil, "", fmt.Errorf("%s only runs in a release (no %s)", PrepareReleaseFlag, targetEnv)
	}
	role, imports, err := ProjectRoles(p.dir)
	if err != nil {
		return nil, "", err
	}
	self, _ := p.env.Lookup("COMPOSE_PROJECT_NAME")
	host, err := Running()
	if err != nil {
		return nil, "", err
	}

	if role != "" {
		holders := host.Holders(role)
		for _, c := range holders {
			if c.Project != self {
				return nil, "", report.Refused(fmt.Errorf("role %s is held by %s on this host: one compose project per role (%s=%s)", role, c.Name(), RoleLabel, role))
			}
		}
		if len(holders) == 0 && !reload {
			taken = role
		}
	}

	// Required sources not running yet are waited for a while: a proxy
	// restarting should not fail a release.
	deadline := time.Now().Add(WaitForExporters)
	for waited := false; ; {
		missing := ""
		for _, imp := range imports {
			if p.setByTarget(imp.Var) || imp.Optional {
				continue
			}
			if e, err := host.Resolve(imp); err == nil && e.Project == "" {
				missing = imp.Source
			}
		}
		if missing == "" || !time.Now().Before(deadline) {
			break
		}
		if !waited {
			Progress(fmt.Sprintf("waiting up to %s for %s to run", WaitForExporters, missing))
			waited = true
		}
		time.Sleep(2 * time.Second)
		if host, err = Running(); err != nil {
			return nil, "", err
		}
	}

	var lines []string
	for _, imp := range imports {
		if p.setByTarget(imp.Var) {
			said = append(said, fmt.Sprintf("%s: set by the target, not imported from %s", imp.Var, imp.Source))
			continue
		}
		e, err := host.Resolve(imp)
		if err != nil {
			return said, "", fmt.Errorf("%s: %w", imp, err)
		}
		if !e.Found {
			if !imp.Optional {
				return said, "", report.Refused(&report.Failure{Msg: fmt.Sprintf("%s: %s", imp, e.Why(imp)), Remedies: p.importFixes(e, imp)})
			}
			said = append(said, fmt.Sprintf("%s: %s, not imported (optional)", imp.Var, e.Why(imp)))
			continue
		}
		if err := checkValue(e.Value); err != nil {
			return said, "", report.Refused(fmt.Errorf("%s: %w", imp, err))
		}
		lines = append(lines, DotenvLine(imp.Var, e.Value))
		from := imp.Source
		if e.Project != imp.Source {
			from += " (" + e.Project + ")"
		}
		said = append(said, fmt.Sprintf("%s=%s, from %s", imp.Var, e.Value, from))
	}
	if reload {
		return said, "", writeReloadTarget(targetEnv, lines)
	}
	if len(lines) > 0 {
		f, err := os.OpenFile(targetEnv, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			return nil, "", err
		}
		_, err = f.WriteString(ImportedMarker + "\n" + strings.Join(lines, "\n") + "\n")
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return nil, "", err
		}
	}
	return said, taken, nil
}

// importFixes are the ways past a required import imp that e cannot
// give: a release may change its code, a full restore (remote.RestoreByEnv
// in its caller's environment) runs the snapshot's as it is, and one with
// --with-env (remote.RestoreEnvEnv) reads the snapshot's shared/.env in
// place of the target's, keeping the project's and the instance's.
func (p *loadedProject) importFixes(e Exporter, imp Import) []report.Remedy {
	fixes := []report.Remedy{report.Fix(e.Fix(imp))}
	_, restore := p.env.caller[remote.RestoreByEnv]
	switch {
	case p.env.caller[remote.RestoreEnvEnv] != "":
		return append(fixes,
			report.Fix(fmt.Sprintf("to restore with --with-env, set %s with --vars-project set, for every environment of the project on this server: --with-env leaves that value in place", imp.Var)),
			report.Fix(fmt.Sprintf("to restore with this environment's variables in place of the snapshot's, set %s with --vars set (an empty value counts), then restore without --with-env", imp.Var)))
	case restore:
		return append(fixes, report.Fix(fmt.Sprintf("to restore without importing it, set %s for this environment with --vars set (an empty value counts)", imp.Var)))
	}
	return append(fixes,
		report.Fix(fmt.Sprintf("to release without importing it, set %s for this environment, in the config's env: or with --vars set (an empty value counts)", imp.Var)),
		report.Fix(fmt.Sprintf("make the import optional for every target, a ? at the end of its label in compose.yaml:\n- %s?", imp)))
}

// setByTarget says whether the environment sets v itself: a value it
// imported at its release (below ImportedMarker) does not count, so a
// reload reads it again.
func (p *loadedProject) setByTarget(v string) bool {
	defs := p.env.trace(v)
	return len(defs) > 0 && defs[0].Kind != EnvImported
}

// writeReloadTarget writes targetEnv's own lines, then lines under
// ImportedMarker, into TargetReloadFile beside it, with its mode.
func writeReloadTarget(targetEnv string, lines []string) error {
	data, err := os.ReadFile(targetEnv)
	if err != nil {
		return err
	}
	fi, err := os.Stat(targetEnv)
	if err != nil {
		return err
	}
	own, _, _ := strings.Cut(string(data), ImportedMarker)
	if own != "" && !strings.HasSuffix(own, "\n") {
		own += "\n"
	}
	if len(lines) > 0 {
		own += ImportedMarker + "\n" + strings.Join(lines, "\n") + "\n"
	}
	pending := filepath.Join(filepath.Dir(targetEnv), remote.TargetReloadFile)
	return os.WriteFile(pending, []byte(own), fi.Mode().Perm())
}

// OriginMarker starts the comment over a line a release's target.env has from the config, the
// words after it where the config sets it (remote.OriginWords): what the loader reads into
// the line's definition (EnvDef.Origin), so whatever names the value names the key that set it.
const OriginMarker = "# From "

// OriginLine is the comment over a config line whose origin's words are origin.
func OriginLine(origin string) string { return OriginMarker + origin }

// targetOrigins are the origins of the lines own holds, a release's target.env above
// ImportedMarker, by key: each OriginMarker comment's words, for the line right under it, a
// value never reaching a second line (DotenvLine).
func targetOrigins(own string) map[string]string {
	origins := map[string]string{}
	pending := ""
	for _, line := range strings.Split(own, "\n") {
		if o, ok := strings.CutPrefix(line, OriginMarker); ok {
			pending = strings.TrimSpace(o)
			continue
		}
		if k, _, ok := strings.Cut(line, "="); ok && pending != "" {
			origins[strings.TrimSpace(k)] = pending
		}
		pending = ""
	}
	return origins
}

// ImportedMarker starts the imported lines in a release's target.env.
const ImportedMarker = remote.ImportedMarker

// ImportState is one import of a running compose project and what its
// current release has, for `devopsy --debug imports`.
type ImportState struct {
	Project string
	Import  Import
	// Release is the value in the project's release: imported (Imported),
	// or set by the target itself (Set). Neither: not in a release, or not
	// imported.
	Release       string
	Imported, Set bool
	Released      bool
	// Door is a project user's (its containers the door's, door.DoorLabel): its release is
	// in that user's tree, which the deploy user never reads, so it is not read.
	Door bool
	Now  Exporter
	Err  error
}

// Stale reports whether the release imported a value its source no longer
// exports.
func (s ImportState) Stale() bool {
	return s.Imported && s.Err == nil && s.Now.Found && s.Now.Value != s.Release
}

// ImportStates lists the imports of every compose project running on the
// host, from its containers' labels, and the values in its current release
// (the target.env and .env next to its compose file), a project user's
// aside (ImportState.Door).
func (h Host) ImportStates() []ImportState {
	var states []ImportState
	for _, project := range h.Projects() {
		imports := map[string]Import{}
		dir, doored := "", false
		for _, c := range h.Project(project) {
			if d := c.Labels["com.docker.compose.project.working_dir"]; d != "" {
				dir = d
			}
			if c.Labels[door.DoorLabel] != "" {
				doored = true
			}
			for k, v := range c.Labels {
				if !strings.HasPrefix(k, ImportPrefix) {
					continue
				}
				if imp, err := parseImport(strings.TrimPrefix(k, ImportPrefix), v); err == nil {
					imports[imp.Var] = imp
				}
			}
		}
		if len(imports) == 0 {
			continue
		}
		if doored {
			// That label is the project user's word, and its files are in its tree.
			dir = ""
		}
		set, imported, released := ReleaseEnv(dir)
		vars := make([]string, 0, len(imports))
		for v := range imports {
			vars = append(vars, v)
		}
		sort.Strings(vars)
		for _, v := range vars {
			s := ImportState{Project: project, Import: imports[v], Released: released, Door: doored}
			if val, ok := imported[v]; ok {
				s.Release, s.Imported = val, true
			} else if val, ok := set[v]; ok {
				s.Release, s.Set = val, true
			}
			s.Now, s.Err = h.Resolve(imports[v])
			states = append(states, s)
		}
	}
	return states
}

// ReleaseEnv reads a release's .devopsy/ (dir): what its target sets
// (target.env above the imported lines, and .env), what it imported, and
// whether it is a release at all.
func ReleaseEnv(dir string) (set, imported map[string]string, released bool) {
	set, imported = map[string]string{}, map[string]string{}
	data, err := os.ReadFile(remote.ReleaseFile(dir, remote.TargetEnvFile))
	if dir == "" || err != nil {
		return set, imported, false
	}
	own, after, _ := strings.Cut(string(data), ImportedMarker)
	if m, err := dotenv.UnmarshalWithLookup(own, nil); err == nil {
		maps.Copy(set, m)
	}
	if m, err := dotenv.UnmarshalWithLookup(after, nil); err == nil {
		maps.Copy(imported, m)
	}
	if env, err := os.ReadFile(filepath.Join(dir, ".env")); err == nil {
		if m, err := dotenv.UnmarshalWithLookup(string(env), nil); err == nil {
			maps.Copy(set, m)
		}
	}
	return set, imported, true
}
