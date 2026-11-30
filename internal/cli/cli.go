// Package cli decides what a devopsy invocation runs: a project's custom
// command or `docker compose`. It only builds a Plan; the caller executes it,
// which keeps this package testable.
//
// Rules: the Areas index in AGENTS.md.
package cli

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"github.com/compose-spec/compose-go/v2/dotenv"
	"github.com/compose-spec/compose-go/v2/template"
	"github.com/hanoii/devopsy-cli/internal/howto"
	"github.com/hanoii/devopsy-cli/internal/images"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/skill"
	"github.com/hanoii/devopsy-cli/internal/uids"
	"go.yaml.in/yaml/v3"

	"github.com/hanoii/devopsy-cli/internal/vocab"
)

// ProjectDirName is the directory devopsy looks for.
const ProjectDirName = ".devopsy"

// ExitError carries an exit code and a message for the user.
type ExitError struct {
	Code int
	Msg  string
	// Err, when set, is the error itself (a report.Failure with details
	// and fixes), and Msg is unused.
	Err error
}

func (e *ExitError) Error() string {
	if e.Err != nil {
		return e.Err.Error()
	}
	return e.Msg
}

func (e *ExitError) Unwrap() error { return e.Err }

// Plan is the process to replace devopsy with.
type Plan struct {
	// Path is the executable: a custom command, or "docker" looked up in PATH.
	Path string
	// Args includes argv[0].
	Args []string
	Env  []string
	// Notice is said at debug level (-v) before executing, if not empty.
	// Secrets are masked.
	Notice string
	// NoticeFull replaces Notice with -vv, when Notice leaves a script out.
	NoticeFull string
	// Verbose lines are said at debug level (-v), before Notice. Secrets
	// are masked.
	Verbose []string
	// Starts is set for a compose command that starts containers
	// (startingCommands) without a target: the caller reads the labels
	// and readies mnt's owned entries (MntOwnerLabel) first. Never in a
	// release on a server, where --mnt-owners gives them away at each
	// switch, nor for --dry-run, which starts nothing.
	Starts bool
	// StartsInRelease is set for such a command, or cp (which mounts bind
	// sources afresh), in a release on a server:
	// the caller checks first that no bind source leads out of its entry
	// through a link in the data as it is now (SyncService.LeavingBinds),
	// whatever brought the link (a restore, a sync, an import): Docker
	// resolves bind sources at every start.
	StartsInRelease bool
	// StartsUIDs is set for a command that starts containers in a release on a server (cp
	// aside, which starts none): the caller holds the environment's start locks while compose
	// runs (UIDRoot's claims, UIDOwner's and its project's), so no claim is freed meanwhile.
	StartsUIDs bool
	UIDRoot    string
	UIDOwner   uids.Owner
}

// startingCommands are compose's commands that start or create
// containers, whose bind mounts Docker creates when missing, as root:
// watch starts the services first (unless --no-up), scale creates
// containers, restart starts them again (an entry removed while they
// were stopped comes back root's).
var startingCommands = []string{"up", "start", "restart", "run", "create", "watch", "scale"}

// ComposeGlobalValueFlags are compose's global flags that take a value as the
// next argument, the one table of them (a project user's compose reads it too).
var ComposeGlobalValueFlags = []string{"--ansi", "--env-file", "-f", "--file", "--parallel", "--profile", "--progress", "-p", "--project-name", "--project-directory"}

// composeCommand is the compose command in args (what follows docker
// compose), past its global flags: "" without one.
func composeCommand(args []string) string {
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case slices.Contains(ComposeGlobalValueFlags, a):
			i++
		case strings.HasPrefix(a, "-"):
		default:
			return a
		}
	}
	return ""
}

// ComposeValueFlags are the flags of compose's commands that take a value as the next
// argument (compose 5.5's --help for each), the one table of them: dryRun never takes a value
// for a flag (run --name --dry-run names the container --dry-run, and starts it), and a
// project user's compose finds where exec's and run's service is (composeHelp: run -u root
// --help is compose's help).
var ComposeValueFlags = map[string][]string{
	"up":      {"--attach", "--exit-code-from", "--no-attach", "--pull", "--scale", "-t", "--timeout", "--wait-timeout"},
	"start":   {"--wait-timeout"},
	"restart": {"-t", "--timeout"},
	"create":  {"--pull", "--scale"},
	"run": {"--cap-add", "--cap-drop", "--entrypoint", "-e", "--env", "--env-from-file", "-l", "--label", "--name",
		"-p", "--publish", "--pull", "-u", "--user", "-v", "--volume", "-w", "--workdir"},
	"exec":   {"-e", "--env", "--index", "-u", "--user", "-w", "--workdir"},
	"down":   {"--rmi", "-t", "--timeout"},
	"stop":   {"-t", "--timeout"},
	"kill":   {"-s", "--signal"},
	"logs":   {"-n", "--tail", "--since", "--until", "--index"},
	"ps":     {"--filter", "--format", "--status"},
	"images": {"--format"},
}

// dryRun reports whether args (compose's command line) ask for
// compose's --dry-run, a global flag that compose, as cobra parses its
// flags, takes wherever its command's own flags go: before the command,
// and after it up to a -- (up -d app --dry-run included), but for run
// only before its service, past which everything is the container's
// command (run --rm app composer update --dry-run starts app: checked
// with Compose 5.5, review of 2026-10-23, round 4). Never a flag's value
// (ComposeValueFlags, ComposeGlobalValueFlags, which compose takes after the
// command too). The last one says, as a bool flag parses its value
// (--dry-run=0 starts); a value compose cannot parse fails the command,
// which starts nothing.
func dryRun(args []string) bool {
	dry, command := false, ""
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--":
			return dry
		case a == "--dry-run":
			dry = true
		case strings.HasPrefix(a, "--dry-run="):
			v, err := strconv.ParseBool(strings.TrimPrefix(a, "--dry-run="))
			dry = err != nil || v
		case slices.Contains(ComposeGlobalValueFlags, a) || slices.Contains(ComposeValueFlags[command], a):
			i++
		case strings.HasPrefix(a, "-"):
		case command == "":
			command = a
		case command == "run":
			return dry
		}
	}
	return dry
}

// starting sets plan.Starts for args, compose's command line after
// docker compose (Plan.Starts). Every starting command reads the labels,
// whatever the compose files say: a compose config costs about 80 ms
// (measured 2026-11-01), and a scan of the files for the label first
// had to follow include: and extends: and read exactly ComposeConfig's
// files, for projects that nearly all carry it.
func (p *loadedProject) starting(plan *Plan, args []string) {
	command := composeCommand(args)
	starts := slices.Contains(startingCommands, command) && !dryRun(args)
	plan.Starts = starts && !InRelease(p.dir)
	// cp mounts a container's bind sources afresh too, running or
	// stopped (checked on Docker 29.8: a copy into a bind whose source
	// became a link landed where the link leads, as root).
	plan.StartsInRelease = (starts || command == "cp" && !dryRun(args)) && InRelease(p.dir)
	plan.StartsUIDs = starts && p.uidRoot != ""
	plan.UIDRoot, plan.UIDOwner = p.uidRoot, p.uidOwner
}

// Output is returned when devopsy only prints something to stdout.
type Output struct{ Text string }

func (o *Output) Error() string { return o.Text }

// Help is returned when devopsy only has to print usage.
type Help struct {
	Text string
	Code int
}

func (h *Help) Error() string { return h.Text }

// FindProjectDir walks up from dir until it finds a .devopsy directory, refusing one that is not
// the running user's to run (projectOwned): finding a project is never trusting it.
func FindProjectDir(dir string) (string, error) {
	for {
		candidate := filepath.Join(dir, ProjectDirName)
		if fi, err := os.Stat(candidate); err == nil && fi.IsDir() {
			// A link is judged by its own owner, then by its target's, as git does: a link
			// another user made to a directory of root's anyone writes in (/tmp) would pass as
			// root's.
			owners := []os.FileInfo{fi}
			if li, err := os.Lstat(candidate); err == nil && li.Mode()&os.ModeSymlink != 0 {
				owners = []os.FileInfo{li, fi}
			}
			for _, o := range owners {
				if st, ok := o.Sys().(*syscall.Stat_t); ok {
					if err := projectOwned(candidate, int(st.Uid), os.Geteuid(), os.Getenv("SUDO_UID"), os.Getenv(SafeProjectsEnv)); err != nil {
						return "", err
					}
				}
			}
			return candidate, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errNoProject
		}
		dir = parent
	}
}

// errNoProject is FindProjectDir's error when no .devopsy/ is found, told apart from a refusal
// by itself (ProjectRefused), never by its code, which is any failure's.
var errNoProject = &ExitError{Code: 1, Msg: ProjectDirName + "/ not found in this directory or any parent."}

// ProjectRefused says whether err, FindProjectDir's, is a project found and refused
// (projectOwned), not one missing.
func ProjectRefused(err error) bool { return err != nil && !errors.Is(err, errNoProject) }

// SafeProjectsEnv names, read only from devopsy's own environment (never a .env), the projects
// (their directories, the one .devopsy/ is in, :-separated, each with what is below it) run
// whoever owns them: a container's root over a checkout of the runner's user, in CI.
const SafeProjectsEnv = "DEVOPSY_SAFE_PROJECTS"

// projectOwned refuses the project at dot (its .devopsy/, of owner) for the user euid, as git
// refuses a repository of another's: a .devopsy/ in a parent directory (a shared /tmp, an
// unpacked archive) runs its .env and its env capability as whoever runs devopsy below it.
// The user's own and root's pass, root's in one of sudo's caller (sudoUID: sudo devopsy up in
// one's checkout) too, and any project safe names (SafeProjectsEnv).
func projectOwned(dot string, owner, euid int, sudoUID, safe string) error {
	if owner == euid || owner == 0 || euid == 0 && sudoUID == strconv.Itoa(owner) {
		return nil
	}
	dir := filepath.Dir(dot)
	for _, p := range filepath.SplitList(safe) {
		if p = filepath.Clean(p); p != "." && (dir == p || strings.HasPrefix(dir, strings.TrimSuffix(p, "/")+"/")) {
			return nil
		}
	}
	name := func(uid int) string {
		if u, err := user.LookupId(strconv.Itoa(uid)); err == nil {
			return u.Username
		}
		return "uid " + strconv.Itoa(uid)
	}
	// Never "run it as its owner": the owner may be whoever planted it.
	return &ExitError{Code: 1, Err: &report.Failure{Msg: fmt.Sprintf("refused: %s/ is %s's, not %s's: devopsy runs a project's .env and env capability as whoever runs it", dot, name(owner), name(euid)),
		Remedies: []report.Remedy{report.Fix("work outside " + dir + ", or move that .devopsy/ away if it is no project of yours"), report.Fix("a project you trust, name it in "+SafeProjectsEnv+":", "export "+SafeProjectsEnv+"="+remote.QuoteWord(dir))}}}
}

// Env is an ordered set of environment variables.
type Env struct {
	keys   []string
	values map[string]string
	// marked keys are the ones devopsy loaded or computed: what print-env
	// shows.
	marked map[string]bool
	// origin is the first dotenv file that defines a key, even when the
	// caller's environment set it first.
	origin map[string]string
	// caller is the environment devopsy was called with; first and defs are
	// every definition devopsy saw of a key, for TraceEnv: first the ones
	// that win over the caller's, defs the others, by precedence.
	caller map[string]string
	first  map[string][]EnvDef
	defs   map[string][]EnvDef
}

// The kinds of EnvDef.
const (
	EnvCaller   = "caller"
	EnvFile     = "file"
	EnvImported = "imported"
	EnvDevopsy  = "devopsy"
	EnvComputed = "computed"
)

// EnvDef is one place a variable is defined.
type EnvDef struct {
	Kind string
	// Source is the file (EnvFile, EnvImported, EnvComputed), or what
	// devopsy took the value from (EnvDevopsy).
	Source string
	Value  string
}

// EnvVar is a variable and its definitions by precedence: the first one is
// its value, the others are overridden. None: not set.
type EnvVar struct {
	Name string
	Defs []EnvDef
}

// trace returns k's definitions by precedence.
func (e *Env) trace(k string) []EnvDef {
	out := append([]EnvDef{}, e.first[k]...)
	if v, ok := e.caller[k]; ok {
		out = append(out, EnvDef{Kind: EnvCaller, Value: v})
	}
	return append(out, e.defs[k]...)
}

// NewEnv builds an Env from os.Environ-style entries.
func NewEnv(environ []string) *Env {
	e := &Env{values: map[string]string{}, marked: map[string]bool{}, origin: map[string]string{},
		caller: map[string]string{}, first: map[string][]EnvDef{}, defs: map[string][]EnvDef{}}
	for _, kv := range environ {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		e.Set(k, v)
		e.caller[k] = v
	}
	return e
}

// Lookup returns a variable and whether it is set.
func (e *Env) Lookup(k string) (string, bool) {
	v, ok := e.values[k]
	return v, ok
}

// Set sets a variable, keeping first-set order.
func (e *Env) Set(k, v string) {
	if _, ok := e.values[k]; !ok {
		e.keys = append(e.keys, k)
	}
	e.values[k] = v
}

// Unset removes a variable.
func (e *Env) Unset(k string) {
	if _, ok := e.values[k]; !ok {
		return
	}
	delete(e.values, k)
	delete(e.caller, k)
	e.keys = slices.DeleteFunc(e.keys, func(s string) bool { return s == k })
}

// Mark records k as loaded or computed by devopsy.
func (e *Env) Mark(k string) { e.marked[k] = true }

// Marked returns the marked keys that are set, sorted.
func (e *Env) Marked() []string {
	var keys []string
	for k := range e.marked {
		if _, ok := e.values[k]; ok {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

// Environ returns KEY=value entries.
// unfiled is Environ without what a dotenv file set and the caller did not.
func (e *Env) unfiled() []string {
	out := make([]string, 0, len(e.keys))
	for _, k := range e.keys {
		if _, caller := e.caller[k]; caller || e.origin[k] == "" {
			out = append(out, k+"="+e.values[k])
		}
	}
	return out
}

func (e *Env) Environ() []string {
	out := make([]string, 0, len(e.keys))
	for _, k := range e.keys {
		out = append(out, k+"="+e.values[k])
	}
	return out
}

// LoadDotenv adds the variables of file that are not already set, so the
// caller's environment wins, as in compose. Values are parsed and
// interpolated by compose's own parser.
func LoadDotenv(env *Env, file string) error { return loadDotenv(env, file, false) }

// loadDotenv is LoadDotenv, leaving out what a tool reads (remote.ToolVar) when elsewhere: a
// file another server wrote (envFiles).
func loadDotenv(env *Env, file string, elsewhere bool) error {
	if _, err := os.Stat(file); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	vars, err := dotenv.ReadFile(file, env.Lookup)
	if err != nil {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("%s: %v", file, err)}
	}
	if elsewhere {
		maps.DeleteFunc(vars, func(k, _ string) bool { return remote.ToolVar(k) })
	}
	return setDotenv(env, file, vars)
}

// setDotenv sets what file defined, below what env has.
func setDotenv(env *Env, file string, vars map[string]string) error {
	// A release's devopsy-target.env ends with what it imported.
	imported := map[string]string{}
	if b := filepath.Base(file); b == remote.TargetEnvFile || b == remote.TargetReloadFile {
		if data, err := os.ReadFile(file); err == nil {
			if _, after, ok := strings.Cut(string(data), ImportedMarker); ok {
				imported, _ = dotenv.UnmarshalWithLookup(after, nil)
			}
		}
	}
	keys := make([]string, 0, len(vars))
	for k := range vars {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if _, ok := env.Lookup(k); !ok {
			env.Set(k, vars[k])
		}
		env.Mark(k)
		kind := EnvFile
		if _, ok := imported[k]; ok {
			kind = EnvImported
		}
		env.defs[k] = append(env.defs[k], EnvDef{Kind: kind, Source: file, Value: vars[k]})
		if _, ok := env.origin[k]; !ok {
			env.origin[k] = file
		}
	}
	return nil
}

// DotenvLine formats KEY=value so compose's .env parser reads value back
// unchanged, on one line: single quotes, or double quotes with escapes when
// the value has a single quote, a newline or a backslash (single-quoted,
// one before the closing quote escapes it: 'x\' never ends).
func DotenvLine(k, v string) string {
	if !strings.ContainsAny(v, "'\n\\") {
		return k + "='" + v + "'"
	}
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "$", `\$`, "\n", `\n`)
	return k + `="` + r.Replace(v) + `"`
}

var projectNameChars = regexp.MustCompile("[a-z0-9_-]")

// NormalizeProjectName is compose's own normalization (compose-go loader).
func NormalizeProjectName(s string) string {
	s = strings.ToLower(s)
	s = strings.Join(projectNameChars.FindAllString(s, -1), "")
	return strings.TrimLeft(s, "_-")
}

// TopLevelName returns a compose file's `name:`, uninterpolated, or "".
func TopLevelName(composeFile string) (string, error) {
	data, err := os.ReadFile(composeFile)
	if err != nil {
		return "", err
	}
	var doc struct {
		Name string `yaml:"name"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return "", &ExitError{Code: 1, Msg: fmt.Sprintf("%s: %v", composeFile, err)}
	}
	return doc.Name, nil
}

// HasTopLevelName reports whether a compose file sets `name:`.
func HasTopLevelName(composeFile string) (bool, error) {
	name, err := TopLevelName(composeFile)
	return name != "", err
}

// CustomCommands lists the executable files in commands/.
func CustomCommands(projectDir string) []string {
	entries, err := os.ReadDir(filepath.Join(projectDir, "commands"))
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		if isExecutableFile(filepath.Join(projectDir, "commands", e.Name())) {
			names = append(names, e.Name())
		}
	}
	return names
}

func isExecutableFile(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0
}

// CommandDescription reads a command's `## Description:` line, as ddev does,
// from the top of the file.
func CommandDescription(path string) string {
	return commandHeader(path, "## Description:")
}

// commandHeader reads a command's `## <Key>:` line from the top of the file.
func commandHeader(path, key string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	lines := strings.SplitN(string(data), "\n", 40)
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if len(line) > len(key) && strings.EqualFold(line[:len(key)], key) {
			return strings.TrimSpace(line[len(key):])
		}
	}
	return ""
}

// RemoteCommandHelp is the detailed help of each flag that has one, shown by
// `devopsy [@<target>] <flag> [<words>] --help` (HelpAsked); its Usage lines
// are the flag's usage in a usage error (FlagUsage).
var RemoteCommandHelp = map[string]string{
	"--sync": `Usage: devopsy @<target> --sync [--from @<target>] [--accept-image <service>,...] [--yes]

Replaces a child environment's data (shared/mnt, and what its services
hold) with its parent's, then runs its release's run step. A child is an
environment with parent: in config.yaml; its first release syncs on its
own, between switching current and the run step (--release-no-sync skips
that), so --sync is for resyncing later. Nothing goes through this
machine: the parent's server copies into the child's.

  environments:
    prod:
      inherit: [DATA_DATABASE]   # variables every child gets
    dev:
      parent: prod

  --accept-image <service>,...
                    a data service whose devopsy.data.version is lower
                    than the parent's data's (or another tag at it) runs
                    on the copy anyway, its history starting over:
                    refused otherwise, every sync (a custom copy is
                    never checked)
  --from @<target>  copy from another environment of the project instead
                    (@vm1:prod, @a/prod...), with its inherit:
  --yes             do not ask for the environment's name (CI)

Services opt in, with labels on compose services, read by each side from
its own release. A sync is an export of every service with data on the
parent and an import of each on the child:

  devopsy.data=true    it has data (false, or no label: none, neither
                       copied nor touched), copied as:
  devopsy.data.copy=volumes
                       the default: its entries of .devopsy/mnt rsynced
                       (rsync -a --no-D --delete --numeric-ids
                       --modify-window=-1: no device nodes or FIFOs,
                       times to the nanosecond, as root in devopsy's own
                       image, devopsy.internal/util, built on each server), an
                       entry the child owns as its owner's
                       (devopsy.mnt.owner, --chown)
  devopsy.data.copy=custom
                       the parent's data capability's export writes it to
                       stdout, into a file on the child's side; once the
                       export succeeded, the child's import reads it (a
                       database dumped and loaded). No version is checked
                       and the child's history of its images stays: the
                       dump loads through the image that runs there, so
                       the data is that image's
  devopsy.data.copy=none
                       never copied: the child keeps its own
  devopsy.data.exclude=<entry>[,<entry>...]
                       entries of mnt a service with data mounts that are
                       not copied through it anyway (an access log)
  devopsy.data.stop=never|own|import|always
                       when it is stopped, for the whole sync: never (the
                       default); own, while its own data moves (a
                       database copied as files: on both sides); import,
                       while any data is imported (an app: on the child);
                       always, on both sides. own and import are not
                       nested: always is both. What depends_on a stopped
                       service stops with it.

What runs where:
  - the child's server, under its release lock: the prepare child hook,
    its own, import and always services stopped with what depends on
    them, then it waits for the copy; after it, they start (and become
    healthy), the finish child hook runs, then the run step. A failed
    copy restores them and skips the run step; one cut halfway keeps
    them down until a sync completes.
  - the parent's server, under a shared hold of its lock (its releases
    wait): prepare parent, its own and always services stopped with what
    depends on them, the rsync, each stream (export, then the child's
    import: its service brought up first unless stopped), its services
    started, finish parent.

The child stops its set before it knows what the parent copies: with
nothing to copy, its import services were down for a few seconds.

Without any labeled service there is nothing to sync; the run step still
runs.

On one server, one container copies between the two directories. Across
servers, the parent's runs an rsync daemon for the copy and reaches the
child's over SSH with a key made for that sync, which only does its requests
there while it runs: no agent is forwarded, and the child's host must be
reachable from the parent's as ssh -G resolves it ` + vocab.Operator.On + `
(no ProxyCommand or ProxyJump). Both sides are project users, or neither.

The parent comes from the child's instance and the usual server variables
(DEVOPSY_SERVER_<INSTANCE>__<PARENT>, DEVOPSY_SERVER_<INSTANCE>__,
DEVOPSY_SERVER_<PARENT>, DEVOPSY_SERVER), never the child's server:
without one the sync fails naming the variable, or --from names it.
Before copying, the variables the parent's inherit: names are read from
its server's .env files (shared/.env, its inherit.env, the instance's,
the project's, then its parent.env, nearest first) and written as the
child's shared/inherit.env; names are printed, never values. A parent on
another server: its instance's and project's .env, which are that
server's, are copied whole, as written (a ${...} resolves on the
child), as the child's shared/parent.env, naming the parent (the sync's
source: --from too), which a release that does not sync, --reload and
--inherit copy from again. On a sync they go to pending files the sync
reads (labels from them follow the parent's at once) and replace
shared/inherit.env and shared/parent.env once the copy is in.

The data capability (capabilities/data): prepare and finish on both
sides, export on the parent's and import on the child's for the custom
services (devopsy --debug capabilities). Asks for the environment's name,
unless --yes. The log goes with the current release: devopsy @<target>
--log. One service alone, from anywhere to anywhere: --export, --import.
To start a child over instead: --reset.
`,
	"--reset": `Usage: devopsy @<target> --reset [--from @<target>] [--accept-image <service>,...] [--yes]

Starts a child environment over from its parent: a --sync that first
throws away everything of the child's a sync leaves (every container,
of every profile, its named volumes, every entry of shared/mnt, not
only the ones the labels copy), then copies the parent's data in as
on a first release and runs its release's run step. Its release, its
images and its shared/.env (its secrets) stay. The way out of data
nothing else fixes: a sync or an import that did not complete, a copy
of what the parent no longer has.

  --from @<target>  start over from another environment of the project
  --accept-image <service>,...  as for --sync
  --yes             do not ask for the environment's name (CI)

Everything a sync checks comes first, and the child is wiped only at
its first write: a parent that refuses or cannot be reached leaves it
as it was. Cut after that, it is down and marked, like a sync cut
mid-copy, until a sync or a reset completes. A parent with no data
to copy refuses. Children only: on an environment without a parent,
--destroy and a release start it over. Asks for the environment's
name, unless --yes.
`,
	"--export": `Usage: devopsy [@<target>] --export <service>

Writes a service's data to stdout, the way its devopsy.data.copy label says;
everything devopsy says goes to stderr. With a target, in its current
release on the server, under a shared hold of its release lock (a
release waits) and its sync lock (a sync from it waits), the data coming
through SSH.

  custom   the data capability's export <service> (a dump)
  volumes  a tar of the entries of .devopsy/mnt it mounts and its named
           volumes (devopsy.data.exclude honored), made as root in
           devopsy.internal/util with numeric owners and modes: files,
           directories and links only

Stopped meanwhile, then started again: the service when it is labeled
devopsy.data.stop=own or always, every always service, and what depends
on those (devopsy says what and why). An export of a database labeled
own, copied as files, stops its app too.

A service without data (no devopsy.data=true), or with
devopsy.data.copy=none, is refused. --import reads what --export writes,
so data goes from one environment to another without a project command:

  devopsy @prod --export database | devopsy --import database
  devopsy @prod --export storage > storage.tar
  devopsy --export database > database.sql
`,
	"--import": `Usage: devopsy [@<target>] --import <service> [--yes]
       devopsy @<target> --import <service> [--accept-image <service>] [--yes]
       devopsy @<target> --import <service> --resolved [--yes]

Replaces a service's data with stdin, what --export wrote, the way its
devopsy.data.copy label says. stdin goes to a file first (under .devopsy/
` + vocab.NoTarget + `, next to the environment on a server); only once it
is all there does anything change, and the file is removed afterwards.

  custom   the data capability's import <service> reads it, with the
           service brought up first (--no-deps) unless stopped, and
           down again after if it was
  volumes  a tar: each entry of mnt and named volume it carries is
           emptied, then extracted as root in devopsy.internal/util, owners and
           modes as they were, and an entry its labels own given to its
           owner (devopsy.mnt.owner). A truncated tar, one carrying
           entries the service does not mount, or one whose links make
           a bind source lead out of its entry, changes nothing

A volumes tar from --export carries its data's history of versions. On a
target, the service's devopsy.data.version (and a pulled image's tag) is
checked against it before anything stops, as a sync checks its
parent's: a version lower than the data's, or another tag at it, is
refused. --accept-image <service> runs it on the data then, its history
starting over. Each side runs its own image. A tar without it (made by
hand) and every import ` + vocab.NoTarget + ` start the history over, data
of no known version: what next runs on it says its version. A custom import
checks nothing and leaves the history and the image that runs as they
were: its script loads the dump through that image.

Stopped meanwhile: the service when it is labeled devopsy.data.stop=own,
import or always, every import and always service (an app, a worker),
and what depends on those (devopsy says what and why, and names a
running service depending on it without a stop label).

Nothing is replaced until the data has fully arrived. A failure before
the import starts brings back what was stopped. From then on, on a
target, the environment is marked: a failure keeps what was stopped
down, the service and what depends on it too, and nothing runs on it (no
release, rollback or restart) until an import of that service completes;
no other service can be imported meanwhile. When the data itself cannot
complete (an error near the end of a dump), --resolved accepts it as it
is: it asks for the environment's full name and starts what the import
kept down. ` + vocab.Cap(vocab.NoTarget) + ` devopsy keeps no mark: the error says
what it left down.

With a target, asks for the environment's full name (<project>/
[<instance>/]<environment>) on the terminal first (--yes skips it, and
is required without a terminal), then imports under its release lock; a
session cut before the import starts imports nothing, and once it
started the import goes on by itself on the server. A pipe cannot tell an export
that failed halfway from one that ended, so a stream imports what it got
(a tar is checked): when the export can fail, export to a file, check
its exit code, then import that.

  devopsy @prod --export database | devopsy --import database
  devopsy @staging --import database --yes < database.sql
  devopsy @staging --import database --resolved
`,
	"--inherit": `Usage: devopsy @<target> --inherit

Writes the variables the parent's inherit: names, read from the parent's
server, as the child's shared/inherit.env again: a resync of variables
without a copy of data and without the run step, and on another server
its instance's and project's .env again as shared/parent.env (from what
it names: the last sync's source). A sync does the same along with the
data. The child's own shared/.env wins over the inherited file; its
server's instance and project .env come below it, then parent.env.

  environments:
    prod:
      inherit: [DATA_DATABASE, DB_PASSWORD]
    dev:
      parent: prod
`,
	"--init": `Usage: devopsy --init [project]

Writes .devopsy/config.yaml in the project devopsy finds from here, else
in a new .devopsy/ here: the project's name on servers (its directory and
compose names), as given or asked at a terminal, and one environment,
prod, released and rolled back with up -d --wait --remove-orphans. An
existing config.yaml is left as it is; devopsy --debug schema documents
every key.
`,
	"--release": `Usage: devopsy @<target> --release [--from @<target>] [--accept-image <service>,...] [--yes]
       devopsy @<target> --release-sync [--from @<target>] [--accept-image <service>,...] [--yes]
       devopsy @<target> --release-no-sync [--accept-image <service>,...] [--yes]
       devopsy --release

Uploads the project to the target as a new release, makes it current and
runs the target's release steps from .devopsy/config.yaml (required), in
phases:

  environments:
    prod:
      release:
        before:                # before anything changes; a failure stops
          - local: image       #   ` + vocab.Operator.On + `, first
          - remote: maint on   #   on the server, in the current release
        prepare: [secrets]     # on the server, in the new release before it
                               # goes live (then: the variables check)
        run: deploy            # once it is current: the release itself
        after:                 # once live; a failure is only reported
          - remote: maint off  #   on the server first
          - local: notify      #   then ` + vocab.Operator.On + `
      # or only the run step:
      # release: deploy

After prepare, devopsy checks that every variable compose requires
(${VAR:?message}) is set, with the env capability included; a missing one
fails the release before it goes live, listing what to set (--vars set).
Then devopsy gets the images, before the release goes live: in build mode
it pulls the services without a build and builds the others (--pull), in
image mode it pulls them all, so a tag missing from the registry fails
there. The run step only starts them. Each release
keeps its images under a tag of its own (devopsy-<compose name>-<id>), so
a rollback runs exactly what that release ran, without building or
pulling. Pruning a release removes its tags, and the images no other
release on the server still tags (docker image prune -f after); when
another release is using the server's images it skips, and the next
release prunes. When run fails, current goes back to the previous release, which
gets its own images back and is restarted with its own run step, from
its own config on the server (its rollback:, else its release:).

Each step is a devopsy command line, split on spaces. The remote steps
share one SSH session, under the release lock: hence local before steps
first and local after steps last. Local steps get the target's env and
DEVOPSY_RELEASE_COMMIT, never the server's shared/.env, and never
DEVOPSY_TARGET: a command that needs the address says ## Needs: target.
Remote before steps run in the current release, so they use its commands;
none run on a first release.

  - build mode (default): uploads the project as git sees it (tracked and
    untracked files, minus gitignored ones, uncommitted changes included).
  - image mode: uploads .devopsy/; images come from a registry.

The release links the server's shared/ (.env, mnt/...) and writes
devopsy-target.env from the target's env in config.yaml, plus
DEVOPSY_RELEASE_COMMIT, the commit released, for image tags. It lands in
<project>[/<instance>]/<environment> under the server's release root
(its user-level config's releases: root, else the deploy user's home).
It keeps the target's or project's releases: keep, else the server's, at
most the server's max_keep (all default 5), counting only releases that
went live: failed ones newer than the oldest kept stay, with their logs.

Before anything runs, every variable the compose files use or the target's
env sets that is named like a secret (PASSWORD, TOKEN, KEY...) must be in
config.yaml's secrets: (masked) or public: (not a secret): otherwise
devopsy asks, and fails without a terminal or with --yes.

The first release of an instance the server does not have yet asks before
creating it (a typo would otherwise make a new site); --yes skips that, for
CI.

Every service with data (devopsy.data=true) says its data's version,
devopsy.data.version (a version like 11.8, or any). A release whose
version for it is lower than its data's, or, at the same version, a
pulled image under another tag than the data's (a pin bumped under a
coarser label), is refused before anything is built or pulled.
--accept-image <service> (comma separated, or repeated) runs it anyway,
its data's history starting over from it; a service the check lets
through runs as it would. --yes never does. A series bump is a higher
devopsy.data.version, from the variable its image reads too.

The first release of a child (an environment with parent:) syncs its
parent's data once current, before its run step, so the run step works on
that data and no empty site is served; a failed copy does not go live.
--release-sync does that on any release, asking for the environment's
name when it already has a current release (--yes skips it): new code
and fresh data with one run step. --release-no-sync never syncs, a
child's first release included (devopsy @<target> --sync --help).
--from @<target> copies from another environment of the project instead
of the parent, as --sync --from does: for a parent whose server only the
address names. Only on a release that syncs.

Without a target, --release runs in place, in the local project: the
release steps under defaults: in config.yaml, prepare, the variables
check, the images (always as build mode: what has a build is built, the
rest pulled), then run. No upload, no switch and nothing to go back to;
no before or after steps, which are ` + vocab.Operator.Poss + ` side of a deploy.
`,
	"--rollback": `Usage: devopsy @<target> --rollback [--accept-image <service>,...] [--yes]

Makes the release before the current one current again (skipping failed
ones) and runs its rollback steps, from the restored release's own
config.yaml on the server, not the checkout's (required there; the
checkout's local before and after steps run ` + vocab.Operator.On + `),
in release's phases: before, prepare and the variables check in the
restored release (a failure changes nothing), run once it is current (a
failure goes back again), after. No upload, and no new imports: the
restored release keeps what it had. Usually the same run step as release:

  environments:
    prod:
      rollback: deploy

The steps and their commands are the restored release's, so they must
exist there.
Rolling back restores that release's files and target env, not data. A
rollback whose devopsy.data.version for a service is lower than its
data's (a release of mariadb 12.1 since), or another tag at it, is
refused before its steps on the server, naming the ways out: a release that
fixes forward, the release snapshot of the older release's data
(--snapshots restore), or --accept-image <service>, which runs it on the
newer data anyway, its history starting over. A rollback within a
version and a tag runs what the names give now. It never asks: --yes is
accepted, and changes nothing. A rollback cut off
past its switch (--status says so) is finished by --rollback again, never
followed by one further back.
`,
	"--reload": `Usage: devopsy @<target> --reload
       devopsy --reload

Applies what changed since the release without another one: variables
(--vars set, --inherit, an edit of shared/.env) and the facts it imports
(a proxy's base domain), in the current release, under the release lock.
It reads the imports again, then checks what a release checks before its
switch: compose's required variables, names, mounts, and that the
variables give every service the image the release fetched (a changed
image: name, build argument or profile needs a release: a reload never
builds or pulls). A failure changes nothing, and so does a session gone
before the checks pass. Then, whatever happens to the session, the new
imports go in, the entries of mnt to their owners, and it runs the
release's reload step (reload: in its config.yaml on the server):

  environments:
    prod:
      reload: deploy

Without one, devopsy's own up -d --wait --no-build --pull never, which
recreates what changed. Never the run step on its own: it may do more
than apply variables (a schema update). A reload that fails leaves the
release live and restarts nothing: --log shows it. Refused on data a
sync, an import or a restore did not complete, as a release is.

Without a target, --reload runs the reload step under defaults: in place,
once compose's required variables are set.
`,
	"--releases": `Usage: devopsy @<target> --releases [--borders | --no-borders]
       devopsy @<target> --releases remove <id|failed>... [--yes]

Lists the releases on the target, newest first: id, who made it, mode,
branch and commit (+dirty when made with uncommitted changes), FAILED
for releases that never went live or whose run step failed, ROLLED BACK
for one a rollback left (never kept nor rolled back to again), IN
PROGRESS for one being released now, INCOMPLETE for one cut off before
it went live, SYNCING for the current one while a sync into it runs, and
CUT for the current one cut off past its switch, its run step perhaps
never run (--status says what finishes it). * marks the current one.
Under each, the images it runs: what a rollback to it restores, and what
removing it may free. Then the images the project's removals left,
because a container (even a stopped one) uses them: each pruning on the
server retries them. --borders draws the list in a box, --no-borders
without one, whatever borders: in the user config says.

remove takes releases away, each with its images, as pruning does: its
tags, and the images no other release on the server still tags (any
environment or project), then docker image prune -f. An id can be its
start, when only one release starts so; failed is every failed, rolled
back or incomplete release (one newer than the current release only by
its id: it may be about to go live), and can go with ids. The current
release is refused, and so is an id that names none or several: nothing
is removed then. Rollbacks cannot go back to a removed release; data in
shared/ is never touched. Asks first at a terminal; --yes for scripts
and CI. It waits for the release lock, and up to 10 minutes for releases
using the server's images.
`,
	"--snapshot": `Usage: devopsy @<target> --snapshot

Takes a snapshot of the environment: the data of every service with data
(devopsy.data=true: its entries of mnt and named volumes, as files,
whatever its copy label), the current release's code and the images
that ran on them, and its shared/.env. Every service with data, any
service writing what it copies, and what depends on them, is stopped
for the moment of the copy, all together.
Where the data clones by reflinks (XFS, btrfs), the copy is a clone,
seconds, and the tars are made from it afterwards. Otherwise the
compressed tars are written while stopped (the downtime), unless the
environment's snapshots: {mirror: true} keeps a mirror of the data
beside the snapshots: the data is first copied into it while everything
runs, then again stopped, only what changed since (the downtime), and
the tars are made from it afterwards, nobody waiting.

Before the services start again a Ctrl-C or a session gone cancels it,
the services started again; past that it finishes on its own, its output
in the server's log (devopsy @<target> --log). Refused on an environment
whose data a sync, an import or a restore left incomplete, with nothing
with data, with a service with data writing a bind from outside the
project or mounting no entry or named volume, with a bind source a
link in its entry leads out of it, with snapshots: {manual: false}, or
without the space for it.
The server's snapshots: {mirror: false} keeps any environment from
keeping a mirror. The environment's snapshots: manual keep
(3) says how many stay, at most the server's snapshots: max_keep; where
they go is the server's snapshots: root, else beside shared/.
`,
	"--snapshots": `Usage: devopsy @<target> --snapshots [--borders | --no-borders]
       devopsy @<target> --snapshots restore <id> [--no-code [--accept-image <service>,...]] [--with-env] [--yes]
       devopsy @<target> --snapshots remove <id>... [--yes]
       devopsy @<target> --snapshots export <id> > <file>
       devopsy @<target> --snapshots import < <file>

Lists the environment's snapshots, newest first: id, kind, the release
it was taken in, when, and its size; IN PROGRESS for one being taken
now, INCOMPLETE for one cut off (the next snapshot finishes it when its
data was complete, else removes it). An id can be its start, when only
one snapshot starts so and devopsy asks first: with --yes it is whole.
--borders draws the list in a box, --no-borders without one, whatever
borders: in the user config says.

restore brings a snapshot back whole, as a new release: its data, its
code and the images that ran on them, with its data's history; a
--rollback after it goes back to the release before. Every service with
data, and what depends on it, is down while the data is written. Its
pulled images run as their names give them now, but on a data service
its data's version refuses them on, the snapshot's image. Its steps are
the restored release's rollback:, else release:.

--no-code restores the data alone under the current release and runs
its run step again. It is refused when the labels no longer fit the
snapshot, or when a service's devopsy.data.version is lower than its
data's (or another tag at it): --accept-image <service> runs it anyway,
its history starting over.

--with-env brings the snapshot's shared/.env back too; without it, the
keys that differ are named, before the question.

It asks for the environment's full name (--yes for scripts and CI). A
restore that cannot finish keeps the services down and the environment
marked until a restore completes.

remove takes snapshots away, each with the images only it holds, as a
release's removal does; a word that names none or several refuses them
all. Asks first at a terminal; --yes for scripts and CI. It waits for
the snapshot lock, and up to 10 minutes for the server's images.

export writes a snapshot to stdout as one tar (its data's tars, code,
manifest, and shared/.env: it carries the environment's secrets);
import stores one from stdin as a snapshot of the environment, under a
new id, on this server or another, checked whole. It needs a current
release: on a new server, release first, then import and restore
(--with-env). Images are not in an export: a restore pulls the pulled
ones as their names give them now and builds the built ones from the
snapshot's code.
`,
	"--env": `Usage: devopsy @<target> --env [--show]
       devopsy --env [--show]

The variables devopsy loads and computes in the current release, as
devopsy --env prints them there: shared/.env, a child's inherit.env, the
instance's and project's .env, devopsy-target.env and the project's env
capability (capabilities/env/compute, from the release on the server, not
your checkout). The values of the
variables the release's config.yaml names in secrets: print as ***, unless
--show.
`,
	"--debug": `Usage: devopsy @<target> --debug [env [--show] [VAR...] | capabilities | labels | imports]
       devopsy --debug [topic]

devopsy --debug, run in the current release on the server: without a topic,
the server's devopsy and docker versions and the project; env, where each
variable of --env comes from there (shared/.env, a child's inherit.env, the
instance's and project's .env, devopsy-target.env and what it imported, the
env capability) and
what each of those overrides, secrets masked unless --show; capabilities, the
release's capabilities and their contracts; labels, the devopsy labels in
its compose files; imports, the imports of every project running on that
host, marking those whose release holds an outdated value as STALE.
environments and schema are about this machine's config: run them without a
target.
`,
	"--log": `Usage: devopsy @<target> --log [<release id>]

Every release, rollback and sync is recorded on the server in the
release's directory, in two logs that --log shows joined: what your
session said and saw up to the switch, or to the run step after a sync
(devopsy-log-session: devopsy's messages, the local steps run and how
they ended, the server's lines, the copy's), and what the server printed
from there on (devopsy-log-server), written whatever happens to your
connection. A rollback's goes with the release
it restores. Kept even when it fails, once the server was reached;
terminal colors and progress redraws are dropped. Logs go with their
releases when they are pruned.

  devopsy @prod --log                   the most recent one
  devopsy @prod --log 20261009113901    that release's (an id, or its start;
                                        devopsy @prod --releases lists them)

Local steps' own output is not in it: it stays on your screen, which
keeps their terminal (docker's progress, colors).
`,
	"--shell": `Usage: devopsy @<target> --shell [service] [exec options...] [-- command...]
       devopsy --shell [service] [exec options...] [-- command...]

A shell in a container of the current release, as devopsy --shell runs it
` + vocab.NoTarget + `: the project's shell capability
(capabilities/shell/open) if it has one; otherwise bash (or sh) in the
service named, else the one labeled devopsy.shell=true in compose.yaml, else
the only one running, as the service's user or its devopsy.shell.user
label. Options go to docker compose exec, like --user root. After --, a
command runs instead of the shell, directly as docker compose exec runs it:
devopsy @<target> --shell -- drush status.
`,
	"--destroy": `Usage: devopsy @<target> --destroy [--yes] [--purge]
       devopsy --destroy [--yes]

Removes the environment from the server, under the release lock, in its
current release: the environment's destroy step if it has one (destroy:
in config.yaml, optional: one devopsy command, while everything runs),
then docker compose down with volumes and the images built without an
image: name, then shared/mnt emptied as root in devopsy.internal/util;
then each release's images, as pruning removes them, then its directory
(releases, shared/ with its data and .env). A failure before the removal
removes nothing. Asks for the target's name, unless --yes (CI, like when
a pull request closes: devopsy @pr-123 --destroy --yes). The project's
and the instance's .env stay: other environments share them. When none
is left in their directory, --purge removes them with it; at a terminal
devopsy asks, and otherwise warns how. --purge works after the
environment is gone too.

Without a target, --destroy does the same in place, with the destroy
step under defaults:, asking for the project's name unless --yes:
containers, volumes, built images and .devopsy/mnt's data. The checkout
stays.
`,
	"--shell-host": `Usage: devopsy @<server> --shell-host [--root]
       devopsy @<target> --shell-host [--root]

Opens your login shell on the server, over SSH: in its release root for a
server named alone, else in the environment's current release, or its
directory for a plain devopsy directory. devopsy and docker compose work
there as on any project. It never depends on the project: the way in when
something is broken. For a shell in a container: devopsy @<target> --shell.

--root logs in as root instead, in root's home, whatever user the address
or ~/.ssh/config names: root's ~/.ssh/authorized_keys must have your key.
`,
	"--environments": `Usage: devopsy @<server> --environments
       devopsy --environments

The project's environments on the server, as addresses: <environment>, or
<instance>/<environment> for a project with instances: true. The project is
the checkout's, or an alias's. Without a target, on every server
DEVOPSY_SERVER, the instances' DEVOPSY_SERVER_<INSTANCE>__ and the
environments' DEVOPSY_SERVER_<ENVIRONMENT> and
DEVOPSY_SERVER_<INSTANCE>__<ENVIRONMENT> name (the caller's environment, then
.devopsy/.env).
`,
	"--upgrade": `Usage: devopsy @<server> --upgrade [vX.Y.Z]
       devopsy --upgrade [vX.Y.Z]

Replaces the server's devopsy with the latest release, or vX.Y.Z, as the
deploy user, who owns it. devopsy --upgrade does the same where it runs. On a
server --server-setup set up, the devopsy now there applies the setup
once per version, asking nothing: it leaves each value someone else set,
and never restarts Docker.
`,
	"--match-server-version": `Usage: devopsy @<server> --match-server-version

Replaces this devopsy with the release the server's devopsy is, older or
newer, as devopsy --upgrade vX.Y.Z does: run in CI after installing, it
reads the project as the server does. Nothing is downloaded when the
versions already match; a server's development build has no release to
match.
`,
	"--server-info": `Usage: devopsy [@<server>] --server-info [--json | --borders | --no-borders]

What the server is, read in one session that changes nothing and waits
for no lock, or without a server the Linux server it runs on (in
--shell-host): its devopsy and release settings, the system (memory,
load, uptime, the memory the kernel keeps for Kexec HandOver and kdump,
whether its clock is synchronized and how far it is from ` + vocab.Operator.Poss + `),
Docker (image store, security options, logs), its setup as
--server-setup judges it, the filesystems of the
release root, Docker's and containerd's data, the snapshot root and /
(free space, reflinks on the release root), the roles projects hold and
what they export, and every environment under the release root with its
current release, its containers and its state. It is laid out in three
parts: server, projects (each environment with its uid and the role it
holds) and leftovers, what may be dead or gone.

What needs attention is a warning under what it is about, marked !, with
its fix:
an older devopsy, a reboot the system asks for, memory Kexec HandOver
keeps as CMA (the kernel's own allocations can run out with memory
free), a clock out of sync, a kernel with AppArmor and no
apparmor_parser (no container starts), logs without a size limit, a
server never set up by devopsy or an item of its setup not devopsy's, a disk
90% full or with less than 5 GB free, no reflinks, a snapshot root on
the release root's filesystem, a tool the server needs missing, a role
held twice, and an environment whose first release failed, cut off past
its switch, with a sync, an import or a restore that did not complete or
an import or a restore under way, services an operation left stopped,
containers restarting, paused, dead, unhealthy or exited on an error of
their own, or a release none of whose containers runs, each as --status
says it. It then exits 3, for
CI: 0 says nothing needs attention. What kdump keeps is said with how to
free it, never warned: crash dumps are a choice. What only the server's
admin can fix carries a code, which a project user passes on: its report
has no fix for it.

Options:
  --json        the facts and the same lines as JSON on stdout, for scripts
                and agents
  --borders     each part in a box, its keys between rules, the default at
                a terminal with borders: true in the user config
  --no-borders  without boxes, whatever borders: says

Examples:
  devopsy @vm1 --server-info
  devopsy @vm1 --server-info --json
`,
	"--gc": `Usage: devopsy @<server> --gc [--dry-run] [--yes]

Removes, as the server's deploy user, what the server keeps that no
release, --destroy or pruning removes, by a record of devopsy's or
Docker's own rule, never because an owner looks gone. In this order:
  one-offs        exited containers of compose run and the like, of an
                  environment of the deploy user's or of a project user's
                  names, finished more than gc: containers ago (a day),
                  never their volumes
  build cache     what Docker's own builder and each project user's
                  builder last used more than gc: build_cache ago (30
                  days); a builder not running keeps its cache
  snapshots       release snapshots whose release is gone, as
                  --snapshots remove prunes them; an environment whose
                  snapshots are in use is skipped
  images          the names in the deploy user's projects' records of
                  names left that can go now, as a release's pruning
                  retries them, then the old tags of devopsy's util image
                  and the dangling images, none a container uses

It lists what it would remove with sizes, asks, then removes, deciding
each removal again: a run cut off leaves only less to remove. It never
removes a tagged image no release holds, a volume, a release, an
environment, or a project user's snapshots; --server-info shows what is
left to look at. It exits 3 when something is left to remove (with
--dry-run, what it lists), for scripts: 0 says nothing is.

The ages are the deploy user's gc: in its config.yaml.

Options:
  --dry-run   list only, ask nothing
  --yes       remove without listing or asking first

Examples:
  devopsy @vm1 --gc --dry-run
  devopsy @vm1 --gc
`,
	"--reboot": `Usage: devopsy @<server> --reboot [--yes]

Reboots the server, as its deploy user, through systemd as root in
devopsy's util image, then waits up to 10 minutes for it to answer on a
new boot. It first says how many containers stop and what waits for a
reboot (/run/reboot-required), and asks for the server's hostname.

It is refused while a release, or another change that holds an
environment's lock, runs in one of the deploy user's environments, or a
setup of the server runs: nothing waits for them. Project users'
releases are not waited for, and one under way is cut. It is refused
too when Docker does not answer or is not this host's, or systemd is
not its init: reboot it as root then.

The containers Docker restarts (a restart policy) come back with it;
--server-info shows the server once it is back.

Options:
  --yes   reboot without asking

Examples:
  devopsy @vm1 --reboot
`,
	"--server-setup": `Usage: devopsy @<server> --server-setup [--yes] [--root <dir>]

Sets up the server for devopsy, as its deploy user, the server named with
its user (@devopsy@vm1:): root's steps go through devopsy's util image.
It refuses what the server lacks (tar, flock, Docker with compose and
buildx under systemd as docker.service, a release root of the deploy
user's) and says why, and warns of the other tools a server needs; a
refusal stops only what needs it, the rest applied, and the run then
exits 1. It installs none of them: devopsy ` + howto.Flag + ` prints
the steps, as root, for what it checks and does not set up.

Then it shows what is not as devopsy wants it, and asks:
  the release root      made when missing, given to the deploy user when
                        root's and empty (releases: root in the deploy
                        user's config.yaml, else its home, never /);
                        while the config has no releases: and the home
                        holds nothing of devopsy's, asked first: the
                        home or a volume mounted at boot, a volume named
                        in config.yaml
  daemon.json           rotated logs (log-driver local), live-restore,
                        and /24 address pools, merged in: every other key
                        stays. A value someone else set is asked about,
                        keep (Enter) or replace; a kept one is not asked
                        again while it stays as it is; one set outside
                        the file (docker.service's flags) is left
  socket buffers        /etc/sysctl.d/90-devopsy-net.conf, which sets
                        7.5 MB at each boot, and the live values raised
                        to it when lower, never lowered
  mounts drop-in        Docker waits at boot for the release root's
                        mounts (a docker.service.d drop-in)
  metadata firewall     containers on Docker's bridges kept off the cloud's
                        metadata services, DNS there aside, loaded at boot
                        and by --server-setup, the door's chains with it
                        where door: is set; firewall: metadata: allow in
                        the deploy user's config.yaml removes it, refused
                        where door: is set or the door's firewall is
                        loaded. Its first load can cut an app off from its
                        instance's credentials there

Docker takes daemon.json when it restarts: it asks to restart it now,
and does if Docker still has it to take once it holds its lock, which
cuts every docker command under way, and stops every container
when Docker does not keep them through it (live-restore). A restart
waits for no release in the deploy user's environments, and is refused
while one runs. Else /run/reboot-required is raised for the next reboot.
A second run changes nothing. What it applied is recorded in server.yaml
beside the deploy user's config.yaml, which marks the server set up.

Options:
  --yes          ask nothing: keep the release root where it is and every
                 value someone changed, restart Docker only when no
                 container runs, and load the metadata firewall (or remove
                 it, for allow)
  --root <dir>   where releases live, in place of the question: named as
                 releases: root in config.yaml; refused once the release
                 root holds something of devopsy's, on a filesystem
                 nothing mounts at boot, or in memory (tmpfs)

Examples:
  devopsy @devopsy@vm1: --server-setup
  devopsy @devopsy@vm1: --server-setup --yes
  devopsy @devopsy@vm1: --server-setup --root /mnt/vol1/releases --yes
`,
	"--ssh-config": `Usage: devopsy @<server> --ssh-config

Prints a Host block for the server, for ~/.ssh/config: Hostname,
User and Port as the target and ssh -G resolve them, then suggestions,
commented out: connection sharing (one connection for all of a release's
sessions instead of a handshake each) and keepalives. It never connects.
`,
	"--vars": `Usage: devopsy @<target> --vars [--show | get KEY | set [--show] KEY... | unset KEY...]
       devopsy @<target> --vars-instance [...]
       devopsy @<server> --vars-project [...]

The target's variables on the server: shared/.env for an environment with
releases (it can be set before the first release), or .devopsy/.env for a
plain directory. These are its secrets and overrides, linked into every
release; config.yaml's env goes to devopsy-target.env instead.

  --vars-instance     the instance's .env instead, shared by its
                      environments (<root>/<project>/<instance>/.env)
  --vars-project      the project's .env on the server, shared by all its
                      environments there (<root>/<project>/.env); the
                      project is the checkout's or an alias's, so a server
                      alone does (@vm1)

The instance's and the project's are that server's: another server has
its own. A child whose parent is on another server gets a copy of the
parent's (shared/parent.env), below its own server's: keep what must
not leave a server in the environment's own .env.

Nearest wins: the caller, the environment's, a child's inherit.env, the
instance's, the project's, a child's parent.env, then devopsy-target.env
and what the release imported, then the env capability.

  --vars [--show]     every variable of the file, secrets (config.yaml's
                      secrets:, the release's or your checkout's) as ***
                      unless --show, then how many more reach the
                      environment from elsewhere (--env lists them all)
  --vars get KEY      the value the environment gets, whatever defines it,
                      on stdout, and where it comes from; --vars-instance
                      and --vars-project get their file's
  --vars set KEY...   each value from your environment, else the project's
                      .env (not for aliases), else a hidden
                      prompt, else stdin (one key only). Existing keys are
                      replaced in place, new ones appended. A key named like
                      a secret that config.yaml's secrets: and public: do
                      not list asks first (fails without a terminal).
    --show            echo what you type at the prompt, for values that are
                      not secrets
  --vars unset KEY... remove them, saying the value left, if any

set and unset edit their file only, and say what that means against the
others: a set over another value names the value it overrides now, with
the unset that brings it back, and one that a nearer file hides, in each
environment it reaches, names those files (when an inherited value hides
it: --vars set, where the environment's own goes, and how the inherited
one goes: the parent's inherit:, then --inherit).

Values never go in arguments: they travel on SSH's stdin, so they stay out
of ps, shell history and CI logs. Running containers keep their old values
until they are recreated, as by the next release; how to recreate them
without one depends on the project.

Examples:
  devopsy @prod --vars set REGISTRY_USER REGISTRY_PASSWORD  # from .env
  printf '%s' "$TOKEN" | devopsy @prod --vars set CF_DNS_API_TOKEN
  devopsy @prod --vars set --show LOG_LEVEL                 # visible prompt
  devopsy @vm1-traefik --vars
  devopsy @b/prod --vars-instance set SITE_ID                # the instance's
  devopsy @vm1 --vars-project set SHARED_KEY                 # the project's
`,
	"--status": `Usage: devopsy [@<target>] --status [--json | --borders | --no-borders]

What is running. In a project: its containers (state and health, as
docker compose ps sees them, a run's left out, and the services with
none), then what the project's status capability prints
(.devopsy/capabilities/status/show), its URL, say. With a target: the
current release there (id, commit, when, by whom, how many releases are
kept), the parent and the last sync for a child, what is running or cut
off on it, the server's disks, then the same from the current release on
the server, its images included.

Exits 3 when something needs attention (a container unhealthy,
restarting or exited on an error, a release none of whose services runs,
a cut operation, a disk nearly full, a warning of the status
capability's), as --server-info does.

Options:
  --json        the same as JSON on stdout, for scripts and agents
  --borders     in a box, its keys between rules, the default at a terminal
                with borders: true in the user config
  --no-borders  without boxes, whatever borders: says

Examples:
  devopsy --status
  devopsy @prod --status
  devopsy @prod --status --json
`,
	"--project-users": `Usage: devopsy @<server> --project-users [list | add <project> |
                                     remove <project> [--destroy [--yes]] |
                                     setup [<directory>] [--yes]]

A server's project users: one Unix user per project, devopsy-<project>,
with no Docker socket. What it finds as docker is devopsy, which asks the
deploy user's devopsy through sudo, and that one checks every request, so
a project user's leaked key reaches its project and not the server or
the others. Asked as the deploy user, the server named with its user
(@devopsy@vm1:). The server needs sudo and acl first: devopsy
` + howto.Flag + ` project-users prints how to install them.
Then setup sets up the rest.

  --project-users           list them: project, whether the Unix user is
                            there, how many keys
  --project-users setup [<directory>]
                            set the server up for them: the directory where
                            devopsy keeps their data (/var/lib/devopsy-door
                            unless named), bind-mounted with nosuid and
                            nodev at every boot and named as door: space:
                            in the deploy user's config, and each user's
                            processes hidden from the others. Shows what is
                            missing and asks once (--yes asks nothing); a
                            second run changes nothing. What is set up
                            another way (an fstab line) is left as it is.
  --project-users add <p>   make devopsy-<p>, its home and, with releases:
                            root elsewhere than the deploy user's home, its
                            tree there, and its entry in the deploy user's
                            config directory. The first one also puts the
                            door on the host (its group, its sudo rules, and
                            sshd's part, which sshd takes at the next
                            reboot). A name that extends another project's,
                            or another extends, is refused: compose names
                            are flat, so shop's admin-prod is shop-admin's
                            prod.
  --project-users remove <p>
                            drop devopsy-<p>'s keys: it logs in no more and
                            the door answers it no more. Its entry, holding
                            its names, its Unix user, home and tree stay.
  --project-users remove <p> --destroy [--yes]
                            the same, then everything devopsy-<p> holds, by
                            the deploy user's own records: its environments'
                            containers, volumes and data, its uid claims,
                            its images, its tree, its home and its Unix
                            user, listed and asked first by <p> typed (--yes
                            asks nothing). No destroy: step of <p>'s runs. A
                            run cut off finishes when run again.

Its keys are --ssh-keys --for <project>.

Examples:
  devopsy @devopsy@vm1: --project-users setup
  devopsy @devopsy@vm1: --project-users add shop
  devopsy @devopsy@vm1: --ssh-keys --for shop add ~/.ssh/id_ed25519.pub
  devopsy @devopsy@vm1: --project-users
`,
	"--ssh-keys": `Usage: devopsy @<server> --ssh-keys [--for <project>] [list | add <public key file> [--restricted] | remove <fingerprint or comment>]
       devopsy [@<server>] --ssh-keys-generate [<name>] [--out <file>] [--for <project>] [--restricted]

The keys that may log in as the deploy user on the server: its
~/.ssh/authorized_keys, edited over the usual session as that user, no
root. Any target on the server does too; the keys are the server's.

  --ssh-keys                list them: fingerprint, type, comment, options
  --ssh-keys add <file>     authorize the public key in <file> (- for stdin)
    --restricted            for a machine's key, like CI's: restrict (no
                            pty, no forwarding) after the file's own
                            options; any command they allow still runs as
                            the deploy user. A person's key is added plain.
  --ssh-keys remove <key>   remove the key with that fingerprint (a prefix
                            will do) or that exact comment. The last key is
                            never removed: it would lock everyone out.
  --for <project>           a project user's keys instead (devopsy-<project>,
                            on a server with project users): the door's,
                            which only the deploy user edits and sshd asks
                            devopsy for. Its last key may go: that is how
                            its logins stop.

--ssh-keys-generate, without a target, makes a local ed25519 pair with
ssh-keygen, ~/.ssh/<name> and .pub (default devopsy-ci; --out another
file), the comment the name. Nothing is sent anywhere: add the .pub to
each server. With a server it then adds the .pub there, as --ssh-keys
add does, with --for and --restricted as add takes them; with --for the
name defaults to the project user's (devopsy-<project>). A pair whose
add fails is removed. The private key never leaves the machine it was
made on.

For CI: generate one, add the .pub with --restricted, store the private key as
a protected file variable, and in the job run devopsy --ssh-option
IdentityFile="$DEVOPSY_SSH_KEY" @<target> --release (or load it into an
agent). Rotate by generating another, adding it, then removing the old one.

Examples:
  devopsy @prod --ssh-keys
  devopsy --ssh-keys-generate ci-prod1
  devopsy @prod --ssh-keys add ~/.ssh/ci-prod1.pub --restricted
  devopsy @prod --ssh-keys add ~/.ssh/id_ed25519.pub
  devopsy @prod --ssh-keys remove ci-prod1
  devopsy @devopsy@vm1: --ssh-keys --for shop add ~/.ssh/id_ed25519.pub
  devopsy @devopsy@vm1: --ssh-keys-generate --for shop --restricted
`,
	"--completion": `Usage: devopsy --completion <shell>

Prints the completion script for bash, zsh or fish, to load from the
shell's startup file:

  source <(devopsy --completion bash)   # ~/.bashrc
  source <(devopsy --completion zsh)    # ~/.zshrc, after compinit
  devopsy --completion fish | source    # fish

The script asks devopsy at every Tab, so it follows the installed version,
and never connects to a server.
`,
	"--context-hash": `Usage: devopsy --context-hash [service]

Prints a hash of what the service's image is built from at HEAD (the
only service with a build: when none is named): the build context as
git tracks it, minus what its dockerignore leaves out, the Dockerfile,
the build: section and each base image by the digest its registry gives
now. To reuse an image across commits that do not change it:

  tag=ctx-$(devopsy --context-hash app)
`,
	"--version": `Usage: devopsy --version

Prints the versions of devopsy, docker (and its daemon's, when it
differs), docker compose and buildx.
`,
	SSHOptionFlag: `Usage: devopsy ` + SSHOptionFlag + ` <key=value> [` + SSHOptionFlag + ` <key=value>]... <command>

Before everything else, as many as needed: an ssh -o for every session
the command opens, after DEVOPSY_SSH_COMMAND's options and before
devopsy's own. devopsy sets ClearAllForwardings=yes and ForwardAgent=no
on every session; ForwardAgent=yes here asks for the agent by hand.

  devopsy ` + SSHOptionFlag + ` ForwardAgent=yes @vm1 --shell-host
`,
	"--probe": `Usage: devopsy --probe [--ip <server ip>] <host>...

For each host, from where devopsy runs: DNS through 1.1.1.1, IPv4 and IPv6
(and whether it points at --ip, either kind, or at a CDN proxy like
Cloudflare: IPv4 ranges only), the certificate the
server presents (at --ip, else where the host resolves; verified against
the system's roots) and an HTTPS request as visitors make it. Exits 1 when
a host has a problem. It knows no proxy: proxies' own commands print the
line to run, like devopsy-template-traefik's domains.
`,
	"--ai-skill": `Usage: devopsy --ai-skill [--stub] [install [--global]]

Prints the skill that teaches an agent (Claude Code, Codex, Cursor) to
work on a project that runs on devopsy: the layout of .devopsy/, the
labels, config.yaml, releases and what devopsy refuses. It is part of
this binary, so it matches this version.

install writes it to ` + skill.Dir + `/SKILL.md in the project (the
directory with .devopsy/, found from here as every command finds it;
outside a project, the current directory), or under $HOME with
--global, and links ` + skill.ClaudeDir + ` to it for Claude Code. Run
it again after an upgrade: a copy devopsy wrote is replaced while it is
as written; one you edited, or any other file there, is refused, so
nothing of yours is overwritten (remove it to take this version).

--stub is the short form: a file that tells the agent to run
devopsy --ai-skill, for a project that would rather not carry the text
(a template, say) and still get the reference that matches the devopsy
installed.
`,
	howto.Flag: "Usage: devopsy " + howto.Flag + " [<topic>|" + howto.AllFlag + "]\n\n" + howto.Help(),
}

func init() {
	// The three releases share one explanation.
	RemoteCommandHelp["--release-sync"] = RemoteCommandHelp["--release"]
	RemoteCommandHelp["--release-no-sync"] = RemoteCommandHelp["--release"]
	RemoteCommandHelp["--vars-project"] = RemoteCommandHelp["--vars"]
	RemoteCommandHelp["--ssh-keys-generate"] = RemoteCommandHelp["--ssh-keys"]
	RemoteCommandHelp["--vars-instance"] = RemoteCommandHelp["--vars"]
}

// DebugHelp is `devopsy --debug --help`.
const DebugHelp = `Usage: devopsy --debug [topic]

What devopsy sees and computes. Without a topic: versions, the project,
environments and aliases. Topics:

  environments [name] [--yaml]
                 environments and aliases with where each value comes from
                 (any address resolved)
  env [--show] [VAR...]
                 the variables devopsy loads and computes (or the ones
                 named), with every place that defines each: the one in
                 use first, then the overridden ones. Secrets masked
                 unless --show
  capabilities   the capabilities devopsy calls and their contracts
  labels         the devopsy labels in the compose files
  imports        the imports of every project running on this host
  schema [--user]
                 every config key, commented: the project's, or with --user
                 this machine's
`

// Usage is devopsy's help. projectDir is "" outside a project.
func Usage(projectDir string) string {
	var b strings.Builder
	b.WriteString(`devopsy: docker compose for projects with a .devopsy/ directory.

Usage:
  devopsy [@<target>] <command> [args...]   a project command, else compose's
  devopsy [@<target>] --<flag>              devopsy's own, below
  devopsy [@<target>] -- <args>             docker compose <args>, always

Where each runs:
    @t   on a target: @[<server>:][<instance>/]<environment>, or an alias
    @s   on a server: @<server> (@<server>: when a name is ambiguous, and
         always with a port or an IPv6 address), or any target's
  [@t]   optional: without it, where devopsy runs, in the project you are in

A target's server, when the address has none, is the first of these set
(the caller's environment, then .devopsy/.env; names upper case, - as _):
    DEVOPSY_SERVER_<INSTANCE>__<ENVIRONMENT>
    DEVOPSY_SERVER_<INSTANCE>__<PATTERN>     pr-*: DEVOPSY_SERVER_<INSTANCE>__PR
    DEVOPSY_SERVER_<INSTANCE>__              at any environment
    DEVOPSY_SERVER_<ENVIRONMENT>             at any instance
    DEVOPSY_SERVER_<PATTERN>                 pr-*: DEVOPSY_SERVER_PR
    DEVOPSY_SERVER
  Its instance is DEVOPSY_INSTANCE's, and which one named the server shows
  in devopsy --debug environments <target>.

`)
	if projectDir == "" {
		b.WriteString("Not in a devopsy project: no .devopsy/ in this directory or above.\n\n")
	} else {
		cmds := CustomCommands(projectDir)
		fmt.Fprintf(&b, "Project commands (%s):\n", filepath.Join(projectDir, "commands"))
		if len(cmds) == 0 {
			helpLine(&b, "", "none", "")
		}
		for _, c := range cmds {
			path := filepath.Join(projectDir, "commands", c)
			run, _ := ReadCommandRun(path)
			typed := c
			if run.RunsLocal() {
				// The prefix is an address: say it still runs on the
				// operator's machine.
				typed += " " + RunsLocallyNote
			}
			helpLine(&b, run.Scope().prefix(), typed, CommandDescription(path))
		}
		b.WriteString(`Any other word is docker compose's, with the project's files: devopsy up -d,
devopsy logs -f <service>; anything else is an error. Compose's own help, as
devopsy's: devopsy -- --help, devopsy <command> --help.

`)
	}
	b.WriteString(flagsHelp())
	b.WriteString("Details of each: devopsy [@<target>] <flag> --help\n")
	b.WriteString("More in the README: https://github.com/hanoii/devopsy-cli\n")
	return b.String()
}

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

// Build decides what to run for args (without argv[0]), from cwd and the
// caller's environment.
func Build(cwd string, args []string, environ []string) (*Plan, error) {
	// A lone flag devopsy does not know needs no project to be a typo; the hidden ones Build
	// takes (devopsy calls them, the help shows none) are its own.
	if len(args) == 0 || (args[0] != "--capability" && args[0] != "--missing-vars") {
		if err := LoneUnknownFlag(args); err != nil {
			return nil, err
		}
	}
	p, err := loadProject(cwd, environ)
	if err != nil {
		return nil, err
	}
	projectDir, env, verbose := p.dir, p.env, p.verbose

	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		return nil, &Help{Text: Usage(projectDir), Code: 0}
	}
	// The command line's own mistakes before the env capability runs the project's code.
	run, err := p.typed(args, environ)
	if err != nil {
		return nil, err
	}
	if err := p.computeEnv(); err != nil {
		return nil, err
	}
	verbose = p.verbose
	switch args[0] {
	case "--env":
		secrets := p.newSecrets()
		if len(args) > 1 {
			secrets = nil
		}
		var b strings.Builder
		for _, k := range env.Marked() {
			v, _ := env.Lookup(k)
			// Masked before quoting: quoting can escape a secret out of sight.
			b.WriteString(DotenvLine(k, secrets.Value(k, v)) + "\n")
		}
		return nil, &Output{Text: b.String()}
	case "--context-hash":
		service := ""
		if len(args) == 2 {
			service = args[1]
		}
		hash, err := ContextHash(p, service)
		if err != nil {
			return nil, &ExitError{Code: 1, Msg: "--context-hash: " + err.Error()}
		}
		return nil, &Output{Text: hash + "\n"}
	case "--capability":
		return capability(p, args[1:])
	case "--missing-vars":
		return nil, missingVars(p)
	case "--shell":
		return shell(p, args[1:])
	case "--":
		// The escape hatch: straight to docker compose, past project
		// commands and the check for compose's commands.
		plan := p.compose(args[1:])
		p.starting(plan, args[1:])
		secrets := p.newSecrets()
		plan.running(secrets)
		plan.Verbose = maskAll(secrets, verbose)
		return plan, nil
	}

	// A custom command can call `devopsy <same name>` to reach the compose
	// command it wraps, without recursing into itself.
	custom := p.command(args[0])
	secrets := p.newSecrets()
	if custom != "" {
		where := p.where()
		if where == Addressed && run.Needs != "" {
			env.Set(CommandTargetEnv, p.address)
		}
		env.Set("DEVOPSY_COMMAND_NAME", args[0])
		cmdArgs := append([]string{custom}, args[1:]...)
		return &Plan{
			Path:    custom,
			Args:    cmdArgs,
			Env:     env.Environ(),
			Verbose: maskAll(secrets, append(verbose, "running '"+strings.Join(cmdArgs, " ")+"'")),
		}, nil
	}

	// A word is a project command, else a docker compose command (typed
	// refused any other first, LoneUnknownFlag a lone flag of none's).
	plan := p.compose(args)
	p.starting(plan, args)
	plan.running(secrets)
	plan.Verbose = maskAll(secrets, verbose)
	return plan, nil
}

// command is the project command word names, its path, "" for none: one a project command
// running devopsy with its own name reaches compose's (DEVOPSY_COMMAND_NAME).
func (p *loadedProject) command(word string) string {
	current, _ := p.env.Lookup("DEVOPSY_COMMAND_NAME")
	custom := filepath.Join(p.dir, "commands", word)
	if current == word || !isExecutableFile(custom) {
		return ""
	}
	return custom
}

// EnvWords is what is wrong with --env's words, nil when nothing is: it takes --show alone. The
// one check, on a server's devopsy (typed) and on the operator's before connecting.
func EnvWords(words []string) *UsageError {
	for _, a := range words {
		if a != "--show" {
			return &UsageError{Flag: "--env", Word: a}
		}
	}
	return nil
}

// typed is what is wrong with args as typed, nil when nothing is, said before the env
// capability (computeEnv) runs the project's code: --env's, --context-hash's and
// --capability's words, where a project command runs, and a word that is no project command
// and no compose command; with a project command's lines when args name one. Flags first
// (compose's global ones, like --profile) go to compose unchecked.
func (p *loadedProject) typed(args, environ []string) (CommandRun, error) {
	switch args[0] {
	case "--env":
		if u := EnvWords(args[1:]); u != nil {
			// On a server, its usage by the session's addresses.
			h := remote.SessionFrom(func(k string) string { v, _ := NewEnv(environ).Lookup(k); return v }).In(remote.ReleaseNames(p.dir))
			u.Address, u.Server = h.Address, h.Server
			return CommandRun{}, u.Err()
		}
	case "--context-hash":
		if len(args) > 2 {
			return CommandRun{}, UsageError{Flag: "--context-hash " + args[1], Word: args[2]}.Err()
		}
	case "--capability":
		if len(args) < 3 {
			return CommandRun{}, WordsError("--capability", args[1:], "<name>", "<action>", "[args...]").Err()
		}
	}
	if strings.HasPrefix(args[0], "-") {
		return CommandRun{}, nil
	}
	if p.command(args[0]) != "" {
		// Where a project command runs, from its lines (## Run:, ## Needs:): a usage error
		// as typed, a lines' error the project's (1). Build runs what this read.
		run, err := CheckCommand(p.dir, args[0], p.where())
		if err != nil && !errors.As(err, new(*ExitError)) {
			err = &ExitError{Code: 1, Err: err}
		}
		return run, err
	}
	if is, compose := isComposeCommand(args[0], p.env.Environ()); !is {
		return CommandRun{}, &ExitError{Code: UsageCode, Msg: unknownWord(args[0], p.dir, compose)}
	}
	return CommandRun{}, nil
}

// where is where a project command of p runs: in a release on a server, addressed from the
// operator's machine, or bare.
func (p *loadedProject) where() Where {
	switch {
	case InRelease(p.dir):
		return OnServer
	case p.addressed:
		return Addressed
	}
	return Bare
}

// running sets the plan's notice: the command line, with an argument of
// several lines (a script, as in `run ... sh -c '<script>'`) only counted;
// -vv shows it whole, as it does the scripts of SSH sessions.
func (plan *Plan) running(secrets *Secrets) {
	short := make([]string, len(plan.Args))
	script := false
	for i, a := range plan.Args {
		short[i] = a
		if n := strings.Count(strings.TrimSpace(a), "\n"); n > 0 {
			short[i] = fmt.Sprintf("<script: %d lines>", n+1)
			script = true
		}
	}
	plan.Notice = secrets.Mask(fmt.Sprintf("running '%s'", strings.Join(short, " ")))
	if script {
		plan.NoticeFull = secrets.Mask(fmt.Sprintf("running '%s'", strings.Join(plan.Args, " ")))
	}
}

// capabilityName is a capability's or action's name: a file name, never a
// path.
var capabilityName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// capability plans `devopsy --capability <name> <action> [args...]`: the
// executable capabilities/<name>/<action>, with the project's environment.
// devopsy calls it, people never do: hidden from help and completion. Its words are
// checked before (typed).
func capability(p *loadedProject, args []string) (*Plan, error) {
	name, action := args[0], args[1]
	if !capabilityName.MatchString(name) || !capabilityName.MatchString(action) {
		return nil, &ExitError{Code: 1, Msg: fmt.Sprintf("--capability: not a capability and action: %q %q", name, action)}
	}
	file := filepath.Join(p.dir, "capabilities", name, action)
	if !isExecutableFile(file) {
		return nil, &ExitError{Code: 1, Msg: fmt.Sprintf("%s does not provide the %s capability's %s action (no executable %s)", filepath.Dir(p.dir), name, action, file)}
	}
	cmdArgs := append([]string{file}, args[2:]...)
	secrets := p.newSecrets()
	return &Plan{
		Path:    file,
		Args:    cmdArgs,
		Env:     p.env.Environ(),
		Verbose: maskAll(secrets, append(p.verbose, "running '"+strings.Join(cmdArgs, " ")+"'")),
	}, nil
}

// ColorForced reports whether colors are wanted without a terminal:
// remote.ColorEnv, or FORCE_COLOR set to anything but 0 or false (chalk's
// convention, honored by many tools). NO_COLOR, checked by the callers,
// wins over both.
func ColorForced(lookup func(string) (string, bool)) bool {
	if v, _ := lookup(remote.ColorEnv); v != "" {
		return true
	}
	return forceColor(lookup)
}

// forceColor says FORCE_COLOR asks for colors (ColorForced).
func forceColor(lookup func(string) (string, bool)) bool {
	v, _ := lookup("FORCE_COLOR")
	return v != "" && v != "0" && !strings.EqualFold(v, "false")
}

// compose plans `docker compose` with the project's files and args,
// named with -f (composeFiles), so compose never reads COMPOSE_FILE:
// every command and ComposeConfig run on the same files.
func (p *loadedProject) compose(args []string) *Plan {
	composeArgs := []string{"docker", "compose"}
	// Compose colors its output itself only for a person's FORCE_COLOR, never for a session's
	// (remote.ColorEnv): there the operator's side paints its lines (report.Paint), and compose
	// 5.0 to 5.5 fails a build with --ansi always and no terminal.
	if noColor, _ := p.env.Lookup("NO_COLOR"); noColor == "" && forceColor(p.env.Lookup) {
		composeArgs = append(composeArgs, "--ansi", "always")
	}
	// Compose reads .env beside the compose file on its own, for what the
	// environment leaves unset: a stand-in for it must be compose's too.
	if p.envFile != "" {
		composeArgs = append(composeArgs, "--env-file", p.envFile)
	}
	// The release's devopsy-compose.yaml goes right after compose.yaml,
	// before the override.
	for i, file := range composeFiles(p.dir) {
		composeArgs = append(composeArgs, "-f", file)
		if f := p.releaseCompose(); i == 0 && f != "" {
			composeArgs = append(composeArgs, "-f", f)
		}
	}
	return &Plan{Path: "docker", Args: append(composeArgs, args...), Env: p.env.Environ()}
}

// releaseCompose is devopsy's own compose file of the release the
// project runs in (images.ComposeFile, beside its code/), between the
// project's compose.yaml and the operator's override: "" outside a
// release, without one, or while a listing asks for the project's files
// alone (images.NoReleaseComposeEnv); a fetch's own (images.FetchFile)
// while a fetch runs (images.FetchComposeEnv), never ComposeFile then.
func (p *loadedProject) releaseCompose() string {
	if v, _ := p.env.Lookup(images.NoReleaseComposeEnv); v != "" {
		return ""
	}
	name := images.ComposeFile
	if v, _ := p.env.Lookup(images.FetchComposeEnv); v != "" {
		name = images.FetchFile
	}
	f := remote.ReleaseFile(p.dir, name)
	if f == "" {
		return ""
	}
	if fi, err := os.Stat(f); err != nil || !fi.Mode().IsRegular() {
		return ""
	}
	return f
}

// Compose plans `docker compose` args with the project's files, never a project command, and
// prints nothing: for shell completion, which runs nothing of the checkout's. Its environment
// is the caller's and what devopsy computes (unfiled), never what the project's files set:
// the docker CLI runs every plugin of a DOCKER_CONFIG a .env names, a checkout's directory.
// Compose reads .env itself beside the compose file, for interpolation alone.
func Compose(cwd string, args []string, environ []string) (*Plan, error) {
	p, err := loadProject(cwd, environ)
	if err != nil {
		return nil, err
	}
	plan := p.compose(args)
	plan.Env = p.env.unfiled()
	return plan, nil
}

func maskAll(s *Secrets, lines []string) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = s.Mask(l)
	}
	return out
}
