// Package cli decides what a devopsy invocation runs: a project's custom
// command or `docker compose`. It only builds a Plan; the caller executes it,
// which keeps this package testable.
//
// Rules: the Areas index in AGENTS.md.
package cli

import (
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/images"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/uids"
	"go.yaml.in/yaml/v3"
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

// exitOf is err as a command's exit: the code an ExitError in its chain carries (a usage error's,
// a wait that gave up's), else 1; nil for nil.
func exitOf(err error) error {
	if err == nil || errors.As(err, new(*ExitError)) {
		return err
	}
	return &ExitError{Code: 1, Err: err}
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
	// Did is what it runs as the server's activity log names it (Did), nil for what writes no
	// line (--dry-run, a compose word that only reads); Dir the project's .devopsy/, where main
	// finds the release it runs in and its services.
	Did *Did
	Dir string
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
// compose), past its global flags (ReadCompose): "" without one.
func composeCommand(args []string) string { return ReadCompose(args).Verb }

// ComposeVerbs are compose 5.5.0's commands (its --help), and convert, config's old name:
// what the server's activity log keeps as a compose word's verb, from this table alone, so a
// line says the same and counts the same whatever was typed before it. A verb compose adds
// later is written as a compose command with no verb until it is added here.
var ComposeVerbs = []string{"attach", "build", "commit", "config", "convert", "cp", "create", "down", "events", "exec",
	"export", "images", "kill", "logs", "ls", "pause", "port", "ps", "publish", "pull", "push", "restart", "rm", "run",
	"scale", "start", "stats", "stop", "top", "unpause", "up", "version", "volumes", "wait", "watch"}

// ComposeValueFlags are the flags of compose's commands that take a value as the next
// argument, from compose 5.5.0's source, its hidden flags (build --progress) and the names it
// normalizes (run --volumes and --labels) included, the one table of them (ReadCompose): a flag's
// value is never read as a flag (run --name --dry-run names the container --dry-run, and starts
// it; build --build-arg --help builds), and a project user's compose finds where exec's and
// run's service is (composeAsksHelp: run -u root --help is compose's help).
var ComposeValueFlags = map[string][]string{
	"attach":  {"--detach-keys", "--index"},
	"build":   {"--build-arg", "--builder", "-m", "--memory", "--progress", "--provenance", "--sbom", "--ssh"},
	"commit":  {"-a", "--author", "-c", "--change", "--index", "-m", "--message"},
	"config":  {"--format", "--hash", "-o", "--output"},
	"cp":      {"--index"},
	"create":  {"--pull", "--scale"},
	"down":    {"--rmi", "-t", "--timeout"},
	"events":  {"--since", "--until"},
	"exec":    {"-e", "--env", "--index", "-u", "--user", "-w", "--workdir"},
	"export":  {"--index", "-o", "--output"},
	"images":  {"--format"},
	"kill":    {"-s", "--signal"},
	"logs":    {"--index", "--since", "-n", "--tail", "--until"},
	"ls":      {"--filter", "--format"},
	"port":    {"--index", "--protocol"},
	"ps":      {"--filter", "--format", "--status"},
	"publish": {"--oci-version"},
	"pull":    {"--policy"},
	"restart": {"-t", "--timeout"},
	"run": {"--cap-add", "--cap-drop", "--entrypoint", "-e", "--env", "--env-from-file", "-l", "--label", "--labels",
		"--name", "-p", "--publish", "--pull", "-u", "--user", "-v", "--volume", "--volumes", "-w", "--workdir"},
	"start":   {"--wait-timeout"},
	"stats":   {"--format"},
	"stop":    {"-t", "--timeout"},
	"up":      {"--attach", "--exit-code-from", "--no-attach", "--pull", "--scale", "-t", "--timeout", "--wait-timeout"},
	"version": {"-f", "--format"},
	"volumes": {"--format"},
}

// dryRun reports whether args (compose's command line) ask for compose's --dry-run, read where
// compose takes its own flags (ReadCompose): before the command, and after it up to a -- (up -d
// app --dry-run included), but for exec and run only before their service, past which
// everything is the container's command (run --rm app composer update --dry-run starts app:
// checked with Compose 5.5). Never a flag's value. The last one says, as a bool flag parses its
// value (--dry-run=0 starts); a value compose cannot parse fails the command, which starts
// nothing.
func dryRun(args []string) bool { return ReadCompose(args).DryRun }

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

// Output is returned when devopsy only prints something to stdout. Read is set where what it
// prints is an environment's values (--env), a read the server's activity log names (Did); Dir
// the project's .devopsy/.
type Output struct {
	Text string
	Read *Did
	Dir  string
}

func (o *Output) Error() string { return o.Text }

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
// whoever owns them: a checkout another user made, trusted.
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
		return "", &ExitError{Code: 1, Err: fmt.Errorf("%s: %w", composeFile, err)}
	}
	return doc.Name, nil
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

// Build decides what to run for args (without argv[0]), from cwd and the
// caller's environment.
func Build(cwd string, args []string, environ []string) (*Plan, error) {
	// devopsy answers no word with its help before it builds anything (main): a caller with
	// none is a usage error, never an index out of range.
	if len(args) == 0 {
		return nil, &ExitError{Code: UsageCode, Err: &report.Failure{Msg: "no command to run", Remedies: []report.Remedy{report.Hint("devopsy's commands:", "devopsy --help")}}}
	}
	// A lone flag devopsy does not know needs no project to be a typo; the hidden ones Build
	// takes (devopsy calls them, the help shows none) are its own.
	if args[0] != "--capability" && args[0] != "--missing-vars" {
		if err := LoneUnknownFlag(args); err != nil {
			return nil, err
		}
	}
	p, err := loadProject(cwd, environ)
	if err != nil {
		return nil, err
	}
	env := p.env
	// The command line's own mistakes before the env capability runs the project's code.
	run, err := p.typed(args, environ)
	if err != nil {
		return nil, err
	}
	if err := p.computeEnv(); err != nil {
		return nil, err
	}
	verbose := p.verbose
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
		return nil, &Output{Text: b.String(), Dir: p.dir, Read: &Did{Kind: activity.KindRead, What: activity.ReadEnv, Shown: len(args) > 1}}
	case "--context-hash":
		service := ""
		if len(args) == 2 {
			service = args[1]
		}
		hash, err := ContextHash(p, service, environ)
		if err != nil {
			return nil, &ExitError{Code: 1, Err: fmt.Errorf("--context-hash: %w", err)}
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
		plan.Did, plan.Dir = composeDid(args[1:]), p.dir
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
			// A command of its own, whose devopsy calls are invocations of their own: no outer
			// session's id or claims reach them (remote.SessionFrom).
			env.Unset(remote.OpEnv)
			env.Unset(remote.ByEnv)
			env.Unset(remote.RunEnv)
		}
		env.Set("DEVOPSY_COMMAND_NAME", args[0])
		cmdArgs := append([]string{custom}, args[1:]...)
		return &Plan{
			Path:    custom,
			Args:    cmdArgs,
			Env:     env.Environ(),
			Verbose: maskAll(secrets, append(verbose, "running '"+strings.Join(cmdArgs, " ")+"'")),
			Did:     &Did{Kind: activity.KindCommand, Command: args[0]},
			Dir:     p.dir,
		}, nil
	}

	// A word is a project command, else a docker compose command (typed
	// refused any other first, LoneUnknownFlag a lone flag of none's).
	plan := p.compose(args)
	p.starting(plan, args)
	plan.Did, plan.Dir = composeDid(args), p.dir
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
			h := p.session()
			u.Address, u.Server = h.Address, h.Server
			return CommandRun{}, u.Err()
		}
	case "--context-hash":
		if len(args) > 2 {
			return CommandRun{}, UsageError{Flag: "--context-hash " + args[1], Word: args[2]}.Err()
		}
	case "--capability":
		if len(args) < 3 {
			return CommandRun{}, WordsError("--capability", args[1:], "<name>", "<action>", "[<args>...]").Err()
		}
	}
	if strings.HasPrefix(args[0], "-") {
		return CommandRun{}, nil
	}
	if p.command(args[0]) != "" {
		// Where a project command runs, from its lines (## Run:, ## Needs:): a usage error
		// as typed, a lines' error the project's (1). Build runs what this read.
		run, err := CheckCommand(p.dir, args[0], p.where())
		return run, exitOf(err)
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

// capability plans `devopsy --capability <name> <action> [<args>...]`: the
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
	// The env capability prints the environment's values as it computes them, unmasked: a read
	// in its line's place.
	did := &Did{Kind: activity.KindCapability, Command: name + " " + action}
	if name == "env" {
		did = &Did{Kind: activity.KindRead, What: activity.ReadCapability, Shown: true}
	}
	return &Plan{
		Path:    file,
		Args:    cmdArgs,
		Env:     p.env.Environ(),
		Verbose: maskAll(secrets, append(p.verbose, "running '"+strings.Join(cmdArgs, " ")+"'")),
		Did:     did,
		Dir:     p.dir,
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
	v, _ := lookup("FORCE_COLOR")
	return v != "" && v != "0" && !strings.EqualFold(v, "false")
}

// compose plans `docker compose` with the project's files and args,
// named with -f (composeFiles), so compose never reads COMPOSE_FILE:
// every command and ComposeConfig run on the same files.
func (p *loadedProject) compose(args []string) *Plan {
	composeArgs := []string{"docker", "compose"}
	// Compose colors its output only at a terminal, as it decides, never forced (--ansi always):
	// compose 5.0 to 5.5 fails a build with it and no terminal, and a session's lines are painted
	// on the operator's side (report.Paint).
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
