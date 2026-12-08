package cli

import (
	"bytes"
	"fmt"
	"maps"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/compose-spec/compose-go/v2/dotenv"

	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/vocab"
)

// Capability describes an interface devopsy defines and a project may
// implement in .devopsy/capabilities/<Name>/<action>. This is what
// `devopsy --debug capabilities` prints, so it lives with the code that
// calls them; docs/capabilities.md has the full contracts.
type Capability struct {
	Name string
	// What it lets devopsy do, in a sentence.
	What string
	// Who implements it, and what in devopsy calls it.
	Who, CalledBy string
	Actions       []CapabilityAction
	// Env is what every action gets in its environment, when it says.
	Env string
}

// CapabilityAction is one executable of a capability.
type CapabilityAction struct {
	Name, Usage, Does string
	// Output is an example of what it prints, when devopsy reads it.
	Output string
}

// Capabilities are the capabilities this devopsy calls.
var Capabilities = []Capability{
	{
		Name:     "env",
		What:     "values a project derives from its environment, like its hosts from COMPOSE_PROJECT_NAME and an imported base domain, computed by the project so devopsy knows none of them",
		Who:      "projects whose compose files or commands need derived values",
		CalledBy: "every devopsy command in the project (not help or completion), with or " + vocab.NoTarget,
		Actions: []CapabilityAction{
			{
				Name:   "compute",
				Usage:  "compute",
				Does:   "gets the project's environment and prints .env lines; devopsy sets those not set yet (the lowest precedence) and devopsy --env shows them. Where it computes nothing for a variable, a line '# needs: <variable> <variables it needs>...' tells devopsy what to set when compose requires it. Runs before every command, so keep it fast; devopsy run inside it skips it",
				Output: "SITE_URL='https://shop-prod.vm1.example.com'",
			},
		},
	},
	{
		Name:     "status",
		What:     "facts of the project's own under devopsy --status, after the containers: its URL, a maintenance mode, a version",
		Who:      "any project with something to say about itself",
		CalledBy: "devopsy [@<target>] --status, with or " + vocab.NoTarget,
		Actions: []CapabilityAction{
			{
				Name:   "show",
				Usage:  "show",
				Does:   "prints what to add, one fact per line as <level>\\t<key>\\t<value>[\\t<fix>] (level info, highlight or warning, a highlight shown in bold, a warning making --status exit 3; fix a command to copy; one key on lines in a row is one fact of several lines), with the project's environment loaded and DEVOPSY_STATUS_RUNNING the services running, space-separated; devopsy aligns and colors them, --status --json prints them as fields, and a line of another shape is warned",
				Output: "warning\\tmaintenance\\ton\\tdevopsy maintenance off",
			},
		},
	},
	{
		Name:     "shell",
		What:     "replaces devopsy's own --shell, for a project needing more than its labels say (devopsy.shell picks the service, devopsy.shell.user the user)",
		Who:      "any project; most need only the labels",
		CalledBy: "devopsy [@<target>] --shell [<service>] [<exec options>...] [-- <command>...]",
		Actions: []CapabilityAction{
			{
				Name:  "open",
				Usage: "open [<service>] [<exec options>...] [-- <command>...]",
				Does:  "gets --shell's arguments and opens an interactive shell, or runs the command after --; devopsy execs it with the terminal attached",
			},
		},
	},
	{
		Name:     DataCapability,
		What:     "moves the data of the services copied as devopsy.data.copy=custom (export, import), in syncs and --export and --import, and hooks into syncs (a child environment's data from its parent's: devopsy @<child> --sync or --reset and a child's first release) with prepare and finish; each runs only when its file is there, besides devopsy's handling of the labels (volumes: its entries of mnt rsynced, or a tar; devopsy.data.stop: what is stopped meanwhile)",
		Who:      "projects whose data a copy of .devopsy/mnt cannot move, like a database to dump, or that ready or sanitize an environment around a sync",
		CalledBy: "devopsy [@<target>] --export <service> (export), devopsy [@<target>] --import <service> (import), and devopsy @<child> --sync or --reset, a child's first release or --release-sync (all four); --import --resolved runs none",
		Actions: []CapabilityAction{
			{
				Name:  "prepare",
				Usage: "prepare parent|child",
				Does:  "in syncs only, on each side, in its current release, before anything is stopped there: the child's under its release lock before the parent's push starts, the parent's under a shared hold of its lock. A failure aborts the sync before anything stops on that side (finish abort runs)",
			},
			{
				Name:  "export",
				Usage: "export <service>",
				Does:  "writes a custom service's data to stdout: on the parent's server in a sync, once what the sync stops there is stopped and the rsync is done, once per custom service in depends_on order; and devopsy --export. Required when a service is copied as custom (checked before anything stops). devopsy spools the output and only imports it once this exited 0. stdin is empty; when the service is in DEVOPSY_DATA_STOP it is stopped: use devopsy run --rm --no-deps -T <service> rather than exec, or refuse",
			},
			{
				Name:  "import",
				Usage: "import <service>",
				Does:  "reads a custom service's data from stdin, what export wrote, complete: on the child's server in a sync, and devopsy --import; the service is up (devopsy starts it with --no-deps first, and stops it again after if it was down) unless it is in DEVOPSY_DATA_STOP. Required on the child when a service is copied as custom there (checked before anything stops anywhere)",
			},
			{
				Name:  "finish",
				Usage: "finish parent|child go|abort|partial",
				Does:  "in syncs only, on each side once the sync ended. The parent's: go or abort, its stopped services back. The child's says what the copy did to its data: go (complete), abort (nothing of the parent's written), both with its stopped services back, or partial (written in part: they stay down, and the hook must not start them). On the child after go it sanitizes what a copy of production should not keep (scrubbed emails and passwords, a login the child did not have) before the release's run step runs",
			},
		},
		Env: "every action gets DEVOPSY_DATA_VOLUMES and DEVOPSY_DATA_CUSTOM, its side's services copied as devopsy.data.copy=volumes and custom (depends_on order), and DEVOPSY_DATA_STOP, what this operation stops on this side (devopsy.data.stop and the services depending on them; at finish ... go|abort they are back up, at finish child partial what stays down), space separated (a stopped custom service is in both); in a sync also DEVOPSY_SYNC_FROM_TARGET and DEVOPSY_SYNC_TO_TARGET (the parent's and child's addresses)",
	},
}

// ImplementedActions lists the actions of c the project at projectDir (its
// .devopsy/) has.
func ImplementedActions(projectDir string, c Capability) []string {
	var have []string
	if projectDir == "" {
		return nil
	}
	for _, a := range c.Actions {
		if isExecutableFile(filepath.Join(projectDir, "capabilities", c.Name, a.Name)) {
			have = append(have, a.Name)
		}
	}
	return have
}

// EnvGuard is set while the env capability runs, so a devopsy it calls
// does not run it again.
const EnvGuard = "DEVOPSY_INTERNAL_ENV_COMPUTE"

// capabilityFile is the env capability of the project at dir.
func capabilityFile(dir string) string { return filepath.Join(dir, "capabilities", "env", "compute") }

// computeEnv runs the project's env capability, if it has one, and sets
// the variables it prints that are not set yet.
func (p *loadedProject) computeEnv() error {
	if _, ok := p.env.Lookup(EnvGuard); ok {
		return nil
	}
	file := capabilityFile(p.dir)
	if !isExecutableFile(file) {
		return nil
	}
	cmd := exec.Command(file)
	cmd.Env = append(p.env.Environ(), EnvGuard+"=1")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		// What it said on its stderr, under its failure.
		if s := strings.TrimSpace(stderr.String()); s != "" {
			return &ExitError{Code: 1, Err: fmt.Errorf("%s: %w\n%s", file, err, s)}
		}
		return &ExitError{Code: 1, Err: fmt.Errorf("%s: %w", file, err)}
	}
	vars, err := dotenv.UnmarshalBytesWithLookup(out, p.env.Lookup)
	if err != nil {
		return &ExitError{Code: 1, Err: fmt.Errorf("%s: its output: %w", file, err)}
	}
	// Read as the output was parsed, before its own variables were set (a value reading
	// one the output prints later would parse otherwise), and masked with its secrets too.
	before := map[string]bool{}
	for k := range vars {
		_, before[k] = p.env.Lookup(k)
	}
	parsed := func(k string) (string, bool) {
		if was, own := before[k]; own && !was {
			return "", false
		}
		return p.env.Lookup(k)
	}
	keys := make([]string, 0, len(vars))
	for k := range vars {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if _, ok := p.env.Lookup(k); !ok {
			p.env.Set(k, vars[k])
			p.env.origin[k] = file
		}
		p.env.Mark(k)
		p.env.defs[k] = append(p.env.defs[k], EnvDef{Kind: EnvComputed, Source: file, Value: vars[k]})
	}
	p.verbose = append(p.verbose, "computed "+file)
	p.needs, p.needsMalformed = readNeeds(out, vars, parsed, p.newSecrets().Mask)
	for _, x := range slices.Sorted(maps.Keys(p.needs)) {
		p.verbose = append(p.verbose, file+" needs "+report.JoinAnd(p.needs[x])+" for "+x)
	}
	if len(p.needsMalformed) > 0 {
		p.verbose = append(p.verbose, file+": "+NeedsMalformed(p.needsMalformed))
	}
	return nil
}

// NeedsPrefix starts a line of the env capability's output that names a variable it did
// not compute and the variables that would make it, all of them needed: a comment, which
// no .env parser takes for a variable.
const NeedsPrefix = "# needs: "

// NeedsMalformed says which lines of the env capability's output start NeedsPrefix and
// do not read as one, by their numbers, never their text.
func NeedsMalformed(lines []int) string {
	ns := make([]string, len(lines))
	for i, n := range lines {
		ns[i] = strconv.Itoa(n)
	}
	if len(ns) == 1 {
		return "line " + ns[0] + " of the env capability's output starts " + strings.TrimSpace(NeedsPrefix) + " and does not read, so devopsy ignores it"
	}
	return "lines " + report.JoinAnd(ns) + " of the env capability's output start " + strings.TrimSpace(NeedsPrefix) + " and do not read, so devopsy ignores them"
}

var needsLine = regexp.MustCompile(`^# needs: [A-Za-z_][A-Za-z0-9_]*( [A-Za-z_][A-Za-z0-9_]*)+$`)

// readNeeds reads the needs lines of the env capability's output out, which parses to
// vars with lookup: each variable to the ones it needs, several lines of one adding up,
// and the line numbers of those starting NeedsPrefix that are no needs line. A line is
// the output's comment only when out parses to the same variables without it, compose-go
// deciding what is inside a quoted value; one inside a value is the value's, never read.
// A line that names a variable among its own needs, directly or through others, or that
// mask changes (a value printed by mistake would make a fix that fails when copied), is
// no needs line either; its text is never kept.
func readNeeds(out []byte, vars map[string]string, lookup func(string) (string, bool), mask func(string) string) (map[string][]string, []int) {
	type read struct {
		line  int
		names []string
	}
	var reads []read
	var malformed []int
	lines := strings.Split(string(out), "\n")
	for i, l := range lines {
		if !strings.HasPrefix(l, strings.TrimSpace(NeedsPrefix)) {
			continue
		}
		without := slices.Concat(lines[:i], lines[i+1:])
		if got, err := dotenv.UnmarshalBytesWithLookup([]byte(strings.Join(without, "\n")), lookup); err != nil || !maps.Equal(got, vars) {
			continue
		}
		names := strings.Split(strings.TrimPrefix(l, NeedsPrefix), " ")
		if !needsLine.MatchString(l) || mask(l) != l || slices.Contains(names[1:], names[0]) {
			malformed = append(malformed, i+1)
			continue
		}
		reads = append(reads, read{i + 1, names})
	}
	build := func(rs []read) map[string][]string {
		needs := map[string][]string{}
		for _, r := range rs {
			for _, n := range r.names[1:] {
				if !slices.Contains(needs[r.names[0]], n) {
					needs[r.names[0]] = append(needs[r.names[0]], n)
				}
			}
		}
		return needs
	}
	// A line one of whose needed variables needs its own back, through others, is in a
	// cycle: those lines go, the others stay.
	all := build(reads)
	reaches := func(from, to string) bool {
		seen, todo := map[string]bool{}, []string{from}
		for len(todo) > 0 {
			n := todo[0]
			todo = todo[1:]
			if n == to {
				return true
			}
			if !seen[n] {
				seen[n] = true
				todo = append(todo, all[n]...)
			}
		}
		return false
	}
	kept := reads[:0:0]
	for _, r := range reads {
		if slices.ContainsFunc(r.names[1:], func(n string) bool { return reaches(n, r.names[0]) }) {
			malformed = append(malformed, r.line)
		} else {
			kept = append(kept, r)
		}
	}
	needs := build(kept)
	slices.Sort(malformed)
	return needs, malformed
}
