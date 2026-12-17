package cli

import (
	"cmp"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/compose-spec/compose-go/v2/template"
	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"go.yaml.in/yaml/v3"
)

// ShellLabel marks the service `devopsy --shell` opens by default, and
// ShellUserLabel the user a service's shell runs as, when not its own: an
// image whose entrypoint drops from root, which compose exec skips.
const (
	ShellLabel     = "devopsy.shell"
	ShellUserLabel = "devopsy.shell.user"
)

// shellCommand runs bash where the image has it, else sh.
const shellCommand = "if command -v bash >/dev/null 2>&1; then exec bash; else exec sh; fi"

// RunningServices lists the project's running services, for --shell when no
// service is named or labeled; replaceable in tests.
var RunningServices = func(p *loadedProject) ([]string, error) {
	plan := p.compose([]string{"ps", "--services", "--status", "running"})
	cmd := exec.Command("docker", plan.Args[1:]...)
	cmd.Env = plan.Env
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	return strings.Fields(string(out)), nil
}

// shell plans `devopsy --shell [<service>] [<exec options>...] [-- <command>...]`:
// a shell in a container, as its service's user, or with a command after
// `--`, that command, run directly like docker compose exec runs it. The
// project's shell capability (capabilities/shell/open) replaces it, with the
// same arguments. Otherwise the service is the one named, else the one
// labeled devopsy.shell=true, else the only one running.
func shell(p *loadedProject, args []string) (*Plan, error) {
	secrets := p.newSecrets()
	open := filepath.Join(p.dir, "capabilities", "shell", "open")
	// A shell with no command after -- is interactive (Did); one with a command is counted.
	interactive := true
	if i := slices.Index(args, "--"); i >= 0 && i+1 < len(args) {
		interactive = false
	}
	if isExecutableFile(open) {
		cmdArgs := append([]string{open}, args...)
		return &Plan{
			Path:    open,
			Args:    cmdArgs,
			Env:     p.env.Environ(),
			Verbose: maskAll(secrets, append(p.verbose, "running '"+strings.Join(cmdArgs, " ")+"'")),
			Did:     &Did{Kind: activity.KindShell, Interactive: interactive},
			Dir:     p.dir,
		}, nil
	}

	var command []string
	if i := slices.Index(args, "--"); i >= 0 {
		args, command = args[:i], args[i+1:]
	}
	service := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		service, args = args[0], args[1:]
	}
	services, labeled, users, err := composeServices(p)
	if err != nil {
		return nil, &ExitError{Code: 1, Err: fmt.Errorf("--shell: %w", err)}
	}
	if service == "" {
		switch {
		case len(labeled) == 1:
			service = labeled[0]
		case len(labeled) > 1:
			return nil, &ExitError{Code: 1, Err: &report.Failure{Msg: fmt.Sprintf("--shell: several services are labeled %s=true (%s)", ShellLabel, strings.Join(labeled, ", ")), Remedies: []report.Remedy{report.Fix("label one"), report.Fix("name it after --shell " + report.Example("--shell "+labeled[0]))}}}
		default:
			running, err := RunningServices(p)
			if err == nil && len(running) == 1 {
				service = running[0]
			} else {
				return nil, &ExitError{Code: 1, Err: &report.Failure{
					Msg:      "--shell: which service?",
					Details:  []string{"services: " + strings.Join(services, ", ")},
					Remedies: []report.Remedy{report.Fix("name it after --shell " + report.Example("--shell "+cmp.Or(strings.Join(services[:min(len(services), 1)], ""), "app"))), report.Fix("label it " + ShellLabel + "=true in compose.yaml")},
				}}
			}
		}
	}
	if user := users[service]; user != "" && !hasUserOption(args) {
		args = append([]string{"--user", user}, args...)
	}
	run := []string{"sh", "-c", shellCommand}
	what := "a shell"
	if len(command) > 0 {
		run, what = command, strings.Join(command, " ")
	}
	plan := p.compose(append(append(append([]string{"exec"}, args...), service), run...))
	plan.Notice = secrets.Mask(fmt.Sprintf("running 'docker compose exec %s' (%s)", strings.TrimSpace(strings.Join(args, " ")+" "+service), what))
	plan.Verbose = maskAll(secrets, p.verbose)
	plan.Did, plan.Dir = &Did{Kind: activity.KindShell, Service: service, Interactive: interactive}, p.dir
	return plan, nil
}

// hasUserOption reports whether exec options already choose a user.
func hasUserOption(args []string) bool {
	for _, a := range args {
		if a == "-u" || a == "--user" || strings.HasPrefix(a, "--user=") || (strings.HasPrefix(a, "-u") && len(a) > 2) {
			return true
		}
	}
	return false
}

// Services lists the services in the compose files of the project at
// projectDir (its .devopsy/), for completion; nil when it cannot tell.
// Names only: their labels are never read, so a label's variable needs
// no value.
func Services(projectDir string) []string {
	if projectDir == "" {
		return nil
	}
	read, err := readComposeServices(projectDir, filepath.Join(projectDir, "compose.yaml"))
	if err != nil {
		return nil
	}
	var services []string
	for _, s := range read {
		if !slices.Contains(services, s.name) {
			services = append(services, s.name)
		}
	}
	sort.Strings(services)
	return services
}

// composeService is one service as one compose file writes it.
type composeService struct {
	file, name string
	labels     yaml.Node
}

// readComposeServices reads the services of the compose file at
// composeFile and of its override in dir, file by file, labels as
// written, an alias or a merge among them written out. Labels are lists
// ("k=v") or maps, as compose allows. The file is compose's, which takes a
// value tagged !!binary anywhere; devopsy reads the services' names and their
// labels by the nodes' text, so the tag is refused there alone
// (composeBinary), and the rest is read past (remote.ReadYAMLWithBinary).
func readComposeServices(dir, composeFile string) ([]composeService, error) {
	files := []string{composeFile}
	for _, name := range []string{"compose.override.yaml", "compose.override.yml"} {
		if fi, err := os.Stat(filepath.Join(dir, name)); err == nil && fi.Mode().IsRegular() {
			files = append(files, filepath.Join(dir, name))
			break
		}
	}
	var read []composeService
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			return nil, err
		}
		var doc struct {
			Services map[string]struct {
				Labels yaml.Node `yaml:"labels"`
			} `yaml:"services"`
		}
		root, err := remote.ReadYAMLWithBinary(data)
		if err == nil && root != nil {
			if err = composeBinary(root); err == nil {
				err = root.Decode(&doc)
			}
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		for name, s := range doc.Services {
			read = append(read, composeService{file: file, name: name, labels: s.Labels})
		}
	}
	return read, nil
}

// composeBinary refuses a !!binary tag in what devopsy reads of a compose file, root its
// text written out: a key beside services:, a service's name, a key of a service, and
// anything at or under a service's labels. Compose reads such a scalar as what its text
// encodes, and devopsy a label as the text itself.
func composeBinary(root *yaml.Node) error {
	under := func(m *yaml.Node, key string) *yaml.Node {
		for i := 0; m != nil && m.Kind == yaml.MappingNode && i+1 < len(m.Content); i += 2 {
			if k := m.Content[i]; k.Kind == yaml.ScalarNode && k.Value == key {
				return m.Content[i+1]
			}
		}
		return nil
	}
	services := under(root, "services")
	if err := cmp.Or(remote.RefuseBinaryKey(root), remote.RefuseBinaryKey(services)); err != nil {
		return err
	}
	for i := 1; services != nil && services.Kind == yaml.MappingNode && i < len(services.Content); i += 2 {
		service := services.Content[i]
		if err := cmp.Or(remote.RefuseBinaryKey(service), remote.RefuseBinary(under(service, "labels"))); err != nil {
			return err
		}
	}
	return nil
}

// composeServices reads the services of the project's compose file and its
// override, those labeled devopsy.shell=true, both sorted, and each
// service's devopsy.shell.user.
func composeServices(p *loadedProject) (services, labeled []string, users map[string]string, err error) {
	read, err := readComposeServices(p.dir, p.composeFile)
	if err != nil {
		return nil, nil, nil, err
	}
	all := map[string]bool{}
	marked := map[string]bool{}
	users = map[string]string{}
	// A label's value takes the project's variables, as compose reads it: a shell user
	// is the service's uid (devopsy.shell.user: "${DEVOPSY_UID:?}:${DEVOPSY_UID:?}").
	value := func(s composeService, key string) (string, bool, error) {
		v, ok := labelValue(s.labels, key)
		if !ok {
			return "", false, nil
		}
		v, err := template.Substitute(v, p.env.Lookup)
		if err != nil {
			return "", false, fmt.Errorf("%s: service %s: %s: %w", s.file, s.name, key, err)
		}
		return v, true, nil
	}
	for _, s := range read {
		all[s.name] = true
		v, ok, err := value(s, ShellLabel)
		if err != nil {
			return nil, nil, nil, err
		}
		if ok {
			marked[s.name] = v == "true"
		}
		if v, ok, err = value(s, ShellUserLabel); err != nil {
			return nil, nil, nil, err
		} else if ok {
			users[s.name] = v
		}
	}
	for name := range all {
		services = append(services, name)
		if marked[name] {
			labeled = append(labeled, name)
		}
	}
	sort.Strings(services)
	sort.Strings(labeled)
	return services, labeled, users, nil
}

// labelValue finds key in a compose labels node, a list of "k=v" or a map.
func labelValue(n yaml.Node, key string) (string, bool) {
	switch n.Kind {
	case yaml.SequenceNode:
		for _, item := range n.Content {
			if k, v, _ := strings.Cut(item.Value, "="); k == key {
				return strings.TrimSpace(v), true
			}
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			if n.Content[i].Value == key {
				return strings.TrimSpace(n.Content[i+1].Value), true
			}
		}
	}
	return "", false
}

// DevopsyLabels lists the devopsy.* labels of each service in the compose
// files of the project at projectDir (its .devopsy/), for --debug.
func DevopsyLabels(projectDir string) (map[string]map[string]string, error) {
	read, err := readComposeServices(projectDir, filepath.Join(projectDir, "compose.yaml"))
	if err != nil {
		return nil, err
	}
	out := map[string]map[string]string{}
	for _, s := range read {
		for k, v := range labelMap(s.labels) {
			if strings.HasPrefix(k, "devopsy.") {
				if out[s.name] == nil {
					out[s.name] = map[string]string{}
				}
				out[s.name][k] = v
			}
		}
	}
	return out, nil
}

// labelMap reads a compose labels node, a list of "k=v" or a map.
func labelMap(n yaml.Node) map[string]string {
	m := map[string]string{}
	switch n.Kind {
	case yaml.SequenceNode:
		for _, item := range n.Content {
			k, v, _ := strings.Cut(item.Value, "=")
			m[k] = strings.TrimSpace(v)
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			m[n.Content[i].Value] = strings.TrimSpace(n.Content[i+1].Value)
		}
	}
	return m
}
