package main

import (
	"cmp"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/images"
	"github.com/hanoii/devopsy-cli/internal/layout"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// debugReads are the topics that print a variable's value, by what the read they write names
// (activity.Line.What): env's masked but with --show, labels' and imports' as they are.
var debugReads = map[string]string{"env": activity.ReadDebug, "labels": activity.ReadLabels, "imports": activity.ReadImports}

// debugTopics are what `devopsy --debug <topic>` explains.
var debugTopics = []string{"environments", "env", "capabilities", "labels", "imports", "schema"}

// runDebug implements `devopsy --debug [environments [name] [--yaml] |
// env [--show] [VAR...] | capabilities | labels | imports]`: what devopsy sees and computes, to explain its
// behavior. On a server (`devopsy @<target> --debug`), the server's view.
func runDebug(cwd string, args []string) int {
	if u := debugArgs(args); u != nil {
		return usage(nil, *u)
	}
	projectDir, _ := cli.FindProjectDir(cwd)
	st := styleFor(os.Stdout)
	topic := ""
	if len(args) > 0 {
		topic = args[0]
	}
	// A topic that prints a value is a read, written before it prints, shown when unmasked.
	if what, ok := debugReads[topic]; ok {
		goRead(projectDir, what, topic != "env" || slices.Contains(args[1:], "--show"))
	}
	switch topic {
	case "":
		debugSummary(st, projectDir)
	case "environments":
		asYAML := slices.Contains(args[1:], "--yaml")
		name := ""
		for _, a := range args[1:] {
			if a != "--yaml" {
				name = a
			}
		}
		return debugTargets(st, projectDir, name, asYAML)
	case "env":
		return debugEnv(st, cwd, args[1:])
	case "capabilities":
		debugCapabilities(st, projectDir)
	case "labels":
		return debugLabels(st, projectDir)
	case "imports":
		return debugImports(st)
	case "schema":
		if slices.Contains(args[1:], "--user") {
			fmt.Print(remote.UserSchema)
		} else {
			fmt.Print(remote.ProjectSchema)
		}
	}
	return 0
}

// debugArgs is what is wrong with --debug's words, nil when nothing is: a topic it does not
// have, or a word its topic does not take (env's are debugEnv's), before anything runs, here
// or on a server.
func debugArgs(args []string) *cli.UsageError {
	if len(args) == 0 {
		return nil
	}
	topic, words := args[0], args[1:]
	// The words each topic takes; a name where it says "".
	takes := map[string][]string{"environments": {"", "--yaml"}, "capabilities": nil, "labels": nil, "imports": nil, "schema": {"--user"}}
	if topic == "env" {
		// --show and any names.
		for _, a := range words {
			if strings.HasPrefix(a, "-") && a != "--show" {
				return &cli.UsageError{Flag: "--debug env", Word: a}
			}
		}
		return nil
	}
	want, ok := takes[topic]
	if !ok {
		return &cli.UsageError{Flag: "--debug", Word: topic, Details: []string{"its topics: " + strings.Join(debugTopics, ", ")}}
	}
	for _, a := range words {
		switch i := slices.Index(want, a); {
		case i >= 0:
			want = slices.Delete(slices.Clone(want), i, i+1)
		case !strings.HasPrefix(a, "-") && slices.Contains(want, ""):
			want = slices.DeleteFunc(slices.Clone(want), func(w string) bool { return w == "" })
		default:
			return &cli.UsageError{Flag: "--debug " + topic, Word: a}
		}
	}
	return nil
}

// pairs is a grid of key and value rows, --debug's: each key in its column at least min wide
// (its rows' indent included), gap spaces after it, painted by key (nil for none).
type pairs struct {
	*layout.Grid
	indent int
	key    func(string) string
}

func newPairs(indent, min, gap int, key func(string) string) *pairs {
	return &pairs{Grid: &layout.Grid{Widths: layout.NewWidths().Min(0, min).Gap(0, gap)}, indent: indent, key: key}
}

// add is a row of k and v, k painted by the grid's key.
func (p *pairs) add(k, v string) { p.addWith(p.key, k, v) }

// addWith is a row of k and v, k painted by paint.
func (p *pairs) addWith(paint func(string) string, k, v string) {
	p.Rows = append(p.Rows, layout.Row{Indent: p.indent, Cells: []layout.Cell{{Text: k, Paint: paint}, {Text: v}}})
}

// line is a row of s alone, running free of the columns.
func (p *pairs) line(s string) {
	p.Rows = append(p.Rows, layout.Row{Indent: p.indent, Cells: []layout.Cell{{Text: s, Span: true}}})
}

func debugSummary(st style, projectDir string) {
	// The fields in two columns, the key bold, at least 22 wide.
	fields := newPairs(0, 22, 1, st.head)
	field := fields.add
	self, _ := os.Executable()
	field("devopsy", version+" "+st.dim("("+tilde(self)+")"))
	compose := "not available"
	if out, err := exec.Command("docker", "compose", "version", "--short").Output(); err == nil {
		compose = strings.TrimSpace(string(out))
	}
	field("docker", strings.TrimPrefix(dockerVersion(), "docker "))
	field("docker compose", compose)
	field("user config", tilde(remote.UserConfigFile()))
	if r, err := remote.ReleaseSettings(); err == nil {
		field("local releases", fmt.Sprintf("root %s, keep %d, max_keep %d %s", tilde(r.Root), r.Keep, r.MaxKeep, st.dim("(for releases landing on this machine)")))
	} else {
		field("local releases", st.warn(err.Error()))
	}
	if projectDir == "" {
		field("project", st.warn("none (no .devopsy/ in this directory or above)"))
	} else {
		files := []string{"compose.yaml"}
		for _, f := range []string{"compose.override.yaml", "compose.override.yml", ".env", remote.InheritFile, "instance.env", "project.env", remote.ConfigFile, remote.LocalConfigFile} {
			if _, err := os.Stat(filepath.Join(projectDir, f)); err == nil {
				files = append(files, f)
			}
		}
		if cli.InRelease(projectDir) {
			files = append(files, "../../"+remote.TargetEnvFile)
			if f := remote.ReleaseFile(projectDir, images.ComposeFile); f != "" {
				if _, err := os.Stat(f); err == nil {
					files = append(files, "../../"+images.ComposeFile)
				}
			}
		}
		field("project", tilde(projectDir)+" "+st.dim("("+strings.Join(files, ", ")+")"))
		field("commands", orNone(cli.CustomCommands(projectDir)))
		switch p, err := remote.LoadProject(projectDir); {
		case err != nil:
			field("name on servers", st.warn(err.Error()))
		case p == nil || p.Name == "":
			field("name on servers", st.warn("none: set project: in "+remote.ConfigFile))
		default:
			v := p.Name
			if p.Instances {
				v += " (instances: @[<server>:]<instance>/<environment>)"
			}
			field("name on servers", v)
		}
	}
	var project, user []string
	for _, t := range remote.Targets(projectDir) {
		if t.User {
			user = append(user, t.Name)
		} else {
			project = append(project, t.Name)
		}
	}
	field("environments", orNone(project))
	if pats := remote.Patterns(projectDir); len(pats) > 0 {
		field("env patterns", strings.Join(pats, ", "))
	}
	for _, k := range []string{remote.ServerVar, remote.InstanceVar} {
		if v := os.Getenv(k); v != "" {
			field(k, v)
		}
	}
	field("aliases", orNone(user))
	var caps []string
	for _, c := range cli.Capabilities {
		if have := cli.ImplementedActions(projectDir, c); len(have) > 0 {
			caps = append(caps, c.Name+" ("+strings.Join(have, ", ")+")")
		}
	}
	field("capabilities", orNone(caps))
	if projectDir != "" {
		if labels, err := cli.DevopsyLabels(projectDir); err == nil {
			field("devopsy labels", orNone(labelList(labels)))
		}
	}
	fmt.Print(fields.String())
	fmt.Printf("\n%s devopsy --debug environments [name or address] [--yaml] | env [--show] [VAR...] | capabilities | labels | imports | schema [--user]\n", st.dim("More:"))
}

// yamlTarget is an environment as devopsy uses it, for --debug environments --yaml.
type yamlTarget struct {
	Address  string            `yaml:"target,omitempty"`
	Host     string            `yaml:"server,omitempty"`
	Path     string            `yaml:"path"`
	Mode     string            `yaml:"mode"`
	Source   string            `yaml:"source,omitempty"`
	Release  *yamlSteps        `yaml:"release,omitempty"`
	Rollback *yamlSteps        `yaml:"rollback,omitempty"`
	Destroy  string            `yaml:"destroy,omitempty"`
	Reload   string            `yaml:"reload,omitempty"`
	Keep     int               `yaml:"keep,omitempty"`
	Parent   *yamlParent       `yaml:"parent,omitempty"`
	Inherit  []string          `yaml:"inherit,omitempty"`
	Env      map[string]string `yaml:"env,omitempty"`
}

// yamlParent is an environment's parent, with its address once it has a
// server.
type yamlParent struct {
	Name    string `yaml:"name"`
	Address string `yaml:"target,omitempty"`
}

// parentOf is t's parent for --debug: its name, and its address or why
// there is none yet.
func parentOf(t *remote.Target) (name, address string) {
	if t.Parent == "" {
		return "", ""
	}
	if p := t.ParentTarget; p != nil && p.Host != "" {
		return t.Parent, p.Address
	}
	return t.Parent, ""
}

type yamlSteps struct {
	Before  []map[string]string `yaml:"before,omitempty"`
	Prepare []string            `yaml:"prepare,omitempty"`
	Run     string              `yaml:"run"`
	After   []map[string]string `yaml:"after,omitempty"`
}

func toYAMLSteps(s *remote.Steps) *yamlSteps {
	if s == nil {
		return nil
	}
	phase := func(steps []remote.Step) []map[string]string {
		var out []map[string]string
		for _, st := range steps {
			where := "local"
			if st.Remote {
				where = "remote"
			}
			out = append(out, map[string]string{where: st.Cmd})
		}
		return out
	}
	return &yamlSteps{Before: phase(s.Before), Prepare: s.Prepare, Run: s.Run, After: phase(s.After)}
}

// debugTargets shows targets as devopsy computes them: with where each value
// came from, or as plain YAML (--yaml).
func debugTargets(st style, projectDir, name string, asYAML bool) int {
	var projectEnv func(string) (string, bool)
	if projectDir != "" {
		env := cli.NewEnv(os.Environ())
		if err := cli.LoadDotenv(env, filepath.Join(projectDir, ".env")); err == nil {
			projectEnv = env.Lookup
		}
	}
	// Every environment and alias, or one: a name, or any address. One typed is loaded as the
	// first argument's (typedTarget), failing with its code (2 none by its grammar, 1 naming
	// nothing configured); the listing of all keeps its errors inline.
	var names []string
	if name != "" {
		if _, err := typedTarget(remote.DescribeTarget, projectDir, name, projectEnv); err != nil {
			return failErr(err)
		}
		names = []string{strings.TrimPrefix(name, "@")}
	}
	for _, t := range remote.Targets(projectDir) {
		if name == "" {
			names = append(names, t.Name)
		}
	}
	if len(names) == 0 {
		report.Error("no environments or aliases")
		return 1
	}

	if asYAML {
		// A mapping node, so the order is Targets' (a map would sort by name).
		out := &yaml.Node{Kind: yaml.MappingNode}
		for _, n := range names {
			t, err := remote.DescribeTarget(projectDir, n, projectEnv)
			if err != nil {
				report.SayErr(report.WarnLevel, fmt.Errorf("%s: %w", n, err))
				continue
			}
			var value yaml.Node
			var parent *yamlParent
			if name, address := parentOf(t); name != "" {
				parent = &yamlParent{Name: name, Address: address}
			}
			if err := value.Encode(&yamlTarget{Address: t.Address, Host: t.Host, Path: t.Path, Mode: t.Mode, Source: t.Source,
				Release: toYAMLSteps(t.Release), Rollback: toYAMLSteps(t.Rollback), Destroy: t.Destroy, Reload: t.Reload, Keep: t.Keep,
				Parent: parent, Inherit: t.Inherit, Env: t.Env}); err != nil {
				return failErr(err)
			}
			out.Content = append(out.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: n}, &value)
		}
		enc := yaml.NewEncoder(os.Stdout)
		enc.SetIndent(2)
		if err := enc.Encode(out); err != nil {
			return failErr(err)
		}
		return 0
	}

	for i, n := range names {
		if i > 0 {
			fmt.Println()
		}
		t, err := remote.DescribeTarget(projectDir, n, projectEnv)
		if err != nil {
			fmt.Printf("%s\n  %s %v\n", st.name(n), st.warn("error:"), err)
			continue
		}
		kind := ""
		if t.User {
			kind = ", alias " + t.Alias
		}
		fmt.Printf("%s  %s\n", st.name(st.head(n)), st.dim("("+tilde(t.File)+kind+")"))
		// Its fields under it, the name bold, at least 9 wide.
		rows := newPairs(2, 2+9, 1, st.head)
		row := func(field, value, from string) {
			if value == "" {
				return
			}
			if from != "" {
				from = "  " + st.dim("("+tilde(from)+")")
			}
			rows.add(field, value+from)
		}
		if t.Host != "" {
			row("target", t.Address, "")
		}
		row("server", cmp.Or(t.Host, st.warn("none yet: @<server>:"+t.Name+", or "+remote.ServerVar)), t.From["server"])
		row("instance", t.Instance, t.From["instance"])
		if t.Project != nil {
			row("project", t.Project.Name, filepath.Join(t.Project.Dir, remote.ConfigFile))
		}
		row("compose", t.ComposeName(), "")
		row("path", t.Path, t.From["path"])
		row("mode", t.Mode, t.From["mode"])
		row("source", t.Source, "")
		row("release", steps(t.Release), t.From["release"])
		row("rollback", steps(t.Rollback), t.From["rollback"])
		row("destroy", t.Destroy, t.From["destroy"])
		row("reload", t.Reload, t.From["reload"])
		if t.Keep > 0 {
			row("keep", fmt.Sprint(t.Keep), t.From["keep"])
		}
		if name, address := parentOf(t); name != "" {
			row("parent", name+" "+cmp.Or(address, st.warn("no server yet")), t.From["parent"])
		}
		row("inherit", strings.Join(t.Inherit, ", "), t.From["inherit"])
		row("snapshots", snapshotsLine(t), "")
		keys := make([]string, 0, len(t.Env))
		for k := range t.Env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		// Each with the key that set it, as the release's file names it (remote.OriginWords).
		for _, k := range keys {
			from := ""
			if key, file := t.EnvOrigin(k); key != "" {
				from = remote.OriginWords(key, file)
			}
			row("env", cli.DotenvLine(k, t.Env[k]), from)
		}
		fmt.Print(rows.String())
	}
	return 0
}

func steps(s *remote.Steps) string {
	if s == nil {
		return ""
	}
	phase := func(steps []remote.Step) string {
		var out []string
		for _, st := range steps {
			out = append(out, st.String())
		}
		return strings.Join(out, ", ")
	}
	parts := []string{}
	if len(s.Before) > 0 {
		parts = append(parts, "before: "+phase(s.Before))
	}
	if len(s.Prepare) > 0 {
		parts = append(parts, "prepare: "+strings.Join(s.Prepare, ", "))
	}
	parts = append(parts, "run: "+s.Run)
	if len(s.After) > 0 {
		parts = append(parts, "after: "+phase(s.After))
	}
	return strings.Join(parts, "; ")
}

// debugEnv traces the project's variables: each with the place that sets it
// and the ones it overrides, by precedence.
func debugEnv(st style, cwd string, args []string) int {
	show := false
	var names []string
	for _, a := range args {
		switch {
		case a == "--show":
			show = true
		default:
			names = append(names, a)
		}
	}
	projectDir, vars, secrets, err := cli.TraceEnv(cwd, os.Environ(), names)
	if err != nil {
		return failErr(err)
	}
	if show {
		secrets = nil
	}
	// Files as the project names them; on servers most are links.
	file := func(path string) string {
		name := path
		if rel, err := filepath.Rel(projectDir, path); err == nil && !strings.HasPrefix(rel, "..") {
			name = rel
		} else if filepath.Base(path) == remote.TargetEnvFile {
			// Beside the release's code/, not in .devopsy/.
			name = remote.TargetEnvFile
		}
		// Only a link is shown with its target: the directories above it
		// may be links too (current, on servers).
		if fi, err := os.Lstat(path); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			return name
		}
		if real, err := filepath.EvalSymlinks(path); err == nil && real != path {
			name += " " + st.dim("(-> "+tilde(real)+")")
		}
		return name
	}
	source := func(d cli.EnvDef) string {
		switch d.Kind {
		case cli.EnvCaller:
			return "the caller's environment"
		case cli.EnvImported:
			return file(d.Source) + ", imported at release"
		case cli.EnvDevopsy:
			return "devopsy, from " + tilde(d.Source)
		case cli.EnvComputed:
			return file(d.Source) + ", computed"
		}
		// A line the release has from the config: where the config sets it.
		if d.Origin != "" {
			return file(d.Source) + ", from " + d.Origin
		}
		return file(d.Source)
	}
	fmt.Println(st.dim("First wins: the caller's environment, .env, inherit.env, instance.env, project.env, devopsy-target.env, the env capability."))
	// Each variable, then where it is set and what it overrides in two
	// columns under it, the first at least as wide as "overridden".
	g := newPairs(2, 2+len("overridden"), layout.DefaultGap, nil)
	line := func(s string) { g.Rows = append(g.Rows, layout.Row{Cells: []layout.Cell{{Text: s, Span: true}}}) }
	def := g.addWith
	for _, v := range vars {
		if len(v.Defs) == 0 {
			line(st.name(v.Name) + " " + st.warn("not set"))
			continue
		}
		// Masked before quoting: quoting can escape a secret out of sight.
		quoted := func(value string) string {
			return strings.TrimPrefix(cli.DotenvLine("", secrets.Value(v.Name, value)), "=")
		}
		line(st.name(v.Name) + "=" + quoted(v.Defs[0].Value))
		for i, d := range v.Defs {
			if i == 0 {
				def(st.ok, "set by", source(d))
				continue
			}
			def(st.warn, "overridden", source(d)+": "+quoted(d.Value))
		}
	}
	fmt.Print(g.String())
	return 0
}

func debugCapabilities(st style, projectDir string) {
	fmt.Println("A capability is an interface devopsy defines and a project may implement:")
	fmt.Println("executables in .devopsy/capabilities/<capability>/<action>, which devopsy runs")
	fmt.Println("(people never do), in the project's directory with its environment.")
	fmt.Println(st.dim("Full contracts: devopsy-cli's docs/capabilities.md."))
	for _, c := range cli.Capabilities {
		fmt.Printf("\n%s\n", st.name(st.head(c.Name)))
		fmt.Printf("  %s\n", wrap(c.What, 76, "  "))
		facts := newPairs(2, 0, 1, st.head)
		fact := facts.add
		fact("implemented by:", c.Who)
		fact("called by:", c.CalledBy)
		if projectDir != "" {
			have := cli.ImplementedActions(projectDir, c)
			if len(have) == 0 {
				fact("this project:", st.warn("does not implement it"))
			} else {
				fact("this project:", st.ok("implements "+strings.Join(have, ", ")))
			}
		}
		fmt.Print(facts.String())
		fmt.Printf("  %s %s\n", st.head("actions:"), st.dim(".devopsy/capabilities/"+c.Name+"/<action>"))
		for _, a := range c.Actions {
			fmt.Printf("    %s\n", st.name(a.Usage))
			fmt.Printf("      %s\n", wrap(a.Does, 72, "      "))
			if a.Output != "" {
				for _, l := range strings.Split(a.Output, "\n") {
					fmt.Printf("        %s\n", st.dim(l))
				}
			}
		}
		if c.Env != "" {
			fmt.Printf("  %s\n    %s\n", st.head("environment:"), wrap(c.Env, 74, "    "))
		}
	}
}

// wrap breaks text into lines of at most width, the next ones indented.
func wrap(text string, width int, indent string) string {
	return strings.Join(layout.Wrap(strings.Join(strings.Fields(text), " "), width), "\n"+indent)
}

func debugLabels(st style, projectDir string) int {
	if projectDir == "" {
		report.Error("--debug labels: not in a devopsy project")
		return 1
	}
	labels, err := cli.DevopsyLabels(projectDir)
	if err != nil {
		return failErr(err)
	}
	fmt.Println(st.head("Labels devopsy reads, on compose services:"))
	for _, l := range [][2]string{
		{cli.ShellLabel + "=true", "the service --shell opens by default"},
		{cli.ShellUserLabel + "=<user>", "the user of its shell and --shell commands, unless --user"},
		{cli.RoleLabel + "=<name>", "a role only one compose project per host holds, checked at --release and a restore"},
		{cli.ExportPrefix + "<KEY>=<value>", "a fact for other projects, read from running containers"},
		{cli.ImportPrefix + "<VAR>=<role or project>/<KEY>[?]", "at --release and a restore, into target.env unless the target sets VAR; ? if optional"},
		{cli.DataLabel + "=true|false", "whether it has data: false, or no label, none, neither copied nor touched"},
		{cli.DataCopyLabel + "=volumes|custom|none", "how a sync, --export and --import carry its data: its mounts under mnt (volumes, the default: rsynced, a tar for --export), the data capability's export and import (custom), or never (none: a sync leaves the child's, --export and --import refuse)"},
		{cli.DataStopLabel + "=never|own|import|always", "when it is stopped while data moves: never (the default), while its own data is exported or imported, while any data is imported, or for every copy; what depends on a stopped service stops with it"},
		{cli.DataExcludeLabel + "=<entry>[,<entry>...]", "entries of mnt a service with data mounts that its copies leave out"},
	} {
		fmt.Printf("  %s\n      %s\n", st.name(l[0]), l[1])
	}
	fmt.Println()
	if len(labels) == 0 {
		fmt.Println("This project sets none.")
	} else {
		fmt.Println(st.head("This project's:"))
		for _, l := range labelList(labels) {
			fmt.Println("  " + l)
		}
	}
	debugHost(st, projectDir)
	return 0
}

// debugHost shows the roles held on this host, through the local docker, and
// what this project's imports resolve to now.
func debugHost(st style, projectDir string) {
	fmt.Println()
	fmt.Println(st.head("On this host (running containers):"))
	host, err := cli.Running()
	if err != nil {
		fmt.Println("  " + st.warn(err.Error()))
		return
	}
	roles := map[string][]string{}
	for _, c := range host {
		r, ok := c.Labels[cli.RoleLabel]
		if ok && !slices.Contains(roles[r], c.Name()) {
			roles[r] = append(roles[r], c.Name())
		}
	}
	if len(roles) == 0 {
		fmt.Println("  no roles")
	}
	for _, r := range slices.Sorted(maps.Keys(roles)) {
		fmt.Printf("  %s  held by %s\n", st.name("role "+r), strings.Join(roles[r], ", "))
		exports := map[string]bool{}
		for _, c := range host {
			if !slices.Contains(roles[r], c.Name()) {
				continue
			}
			for k, v := range c.Labels {
				if strings.HasPrefix(k, cli.ExportPrefix) {
					exports[strings.TrimPrefix(k, cli.ExportPrefix)+"="+v] = true
				}
			}
		}
		for _, e := range slices.Sorted(maps.Keys(exports)) {
			fmt.Printf("    %s %s\n", st.dim("exports"), e)
		}
	}
	_, imports, err := cli.ProjectRoles(projectDir)
	if err != nil {
		fmt.Println("  " + st.warn(err.Error()))
		return
	}
	if len(imports) == 0 {
		return
	}
	fmt.Println()
	fmt.Println(st.head("This project's imports:"))
	_, imported, released := cli.ReleaseEnv(projectDir)
	for _, imp := range imports {
		now := ""
		switch e, err := host.Resolve(imp); {
		case err != nil:
			now = st.warn(err.Error())
		case !e.Found:
			now = st.warn(e.Why(imp))
		default:
			now = fmt.Sprintf("%q from %s", e.Value, e.Project)
		}
		fmt.Printf("  %s\n      now: %s\n", st.name(imp.String()), now)
		if v, ok := imported[imp.Var]; ok {
			fmt.Printf("      this release imported: %q\n", v)
		} else if released {
			fmt.Printf("      this release did not import it (set by the target, or released before the label)\n")
		}
	}
}

// debugImports shows every import of the compose projects running on this
// host against what their current release has: a release keeps what it
// imported, so a changed export needs the importing projects released again.
func debugImports(st style) int {
	host, err := cli.Running()
	if err != nil {
		return failErr(err)
	}
	states := host.ImportStates()
	fmt.Println(st.head("Imports of the compose projects running on this host:"))
	if len(states) == 0 {
		fmt.Println("  none")
		return 0
	}
	stale := 0
	for _, s := range states {
		now := ""
		switch {
		case s.Err != nil:
			now = st.warn(s.Err.Error())
		case !s.Now.Found:
			now = st.warn(s.Now.Why(s.Import))
		default:
			now = fmt.Sprintf("%q from %s", s.Now.Value, s.Now.Project)
		}
		state := ""
		switch {
		case s.Stale():
			state = st.warn("STALE: reload " + s.Project)
			stale++
		case s.Set:
			state = fmt.Sprintf("set by the target: %q", s.Release)
		case s.Imported:
			state = st.ok("current")
		case s.Door:
			state = st.dim("a project user's release, not read")
		case !s.Released:
			state = st.dim("not a release")
		default:
			state = st.warn("not imported by its current release: release it again")
		}
		fmt.Printf("  %s  %s\n", st.name(s.Project), s.Import.String())
		// Its labels as wide as "release:", whether it shows or not.
		g := newPairs(6, 6+len("release:"), 1, nil)
		if s.Imported {
			g.add("release:", fmt.Sprintf("%q", s.Release))
		}
		g.add("now:", now)
		g.line(state)
		fmt.Print(g.String())
	}
	if stale > 0 {
		fmt.Printf("\n%d stale: each release keeps what it imported until a reload or a release, so reload those projects.\n", stale)
	}
	return 0
}

func labelList(labels map[string]map[string]string) []string {
	var out []string
	for service, ls := range labels {
		var kv []string
		for k, v := range ls {
			kv = append(kv, k+"="+v)
		}
		sort.Strings(kv)
		out = append(out, service+": "+strings.Join(kv, ", "))
	}
	sort.Strings(out)
	return out
}

// tilde shows paths under the home directory as ~/...
func tilde(s string) string {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return strings.ReplaceAll(s, home+"/", "~/")
	}
	return s
}

func orNone(list []string) string {
	if len(list) == 0 {
		return "none"
	}
	return strings.Join(list, ", ")
}

// snapshotsLine is t's snapshot settings as they apply, each kind's keep shown when off too
// (a keep set for a kind left off is a mistake to see): manual on, keep 3; release off
// (keep 2); mirror off.
func snapshotsLine(t *remote.Target) string {
	kind := func(name string, s remote.SnapshotSetting) string {
		if s.Enabled {
			return name + " on, keep " + keepWord(s.Keep)
		}
		if s.Keep != 0 {
			return name + " off (keep " + keepWord(s.Keep) + ")"
		}
		return name + " off"
	}
	mirror := "mirror off"
	if t.SnapshotsMirror {
		mirror = "mirror on"
	}
	return kind("manual", t.SnapshotsManual) + "; " + kind("release", t.SnapshotsRelease) + "; " + mirror
}
