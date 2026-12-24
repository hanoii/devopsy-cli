package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/images"

	"github.com/compose-spec/compose-go/v2/dotenv"

	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/testfile"
	"github.com/hanoii/devopsy-cli/internal/vocab"
)

// project creates dir/<name>/.devopsy with the given files (path: content)
// and returns dir/<name>. Paths ending in "*" are written executable,
// without the star. A "target.env" makes it a release, where a server keeps
// one: the root is then <release root>/<project>/[<instance>/]<environment>/
// releases/1/code, the file its devopsy-target.env beside it, given the
// target's lines a release writes (project name, environment prod) unless it
// has its own.
func project(t *testing.T, name string, files map[string]string) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), name)
	if env, ok := files["target.env"]; ok {
		env, base := releaseTarget(env, name)
		root = filepath.Join(filepath.Dir(root), "srv", base, "releases", "1", remote.CodeDir)
		write(t, releaseTargetEnv(root), env)
	}
	for path, content := range files {
		if path == "target.env" {
			continue
		}
		mode := os.FileMode(0o644)
		if strings.HasSuffix(path, "*") {
			path = strings.TrimSuffix(path, "*")
			mode = 0o755
		}
		full := filepath.Join(root, ProjectDirName, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := testfile.Write(full, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// releaseTarget is env with the target's lines a release writes added where it
// has none (DEVOPSY_PROJECT name, DEVOPSY_ENVIRONMENT prod), and the release's
// base under the release root they name.
func releaseTarget(env, name string) (string, string) {
	lines, _ := dotenv.UnmarshalWithLookup(env, nil)
	for _, kv := range [][2]string{{"DEVOPSY_ENVIRONMENT", "prod"}, {"DEVOPSY_PROJECT", name}} {
		k, v := kv[0], kv[1]
		if _, ok := lines[k]; !ok {
			lines[k] = v
			env = DotenvLine(k, v) + "\n" + env
		}
	}
	return env, filepath.Join(lines["DEVOPSY_PROJECT"], lines["DEVOPSY_INSTANCE"], lines["DEVOPSY_ENVIRONMENT"])
}

// releaseTargetEnv is the target env file of the release whose code/ is
// root.
func releaseTargetEnv(root string) string {
	return filepath.Join(filepath.Dir(root), remote.TargetEnvFile)
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func envValue(t *testing.T, env []string, key string) (string, bool) {
	t.Helper()
	for _, kv := range env {
		if k, v, _ := strings.Cut(kv, "="); k == key {
			return v, true
		}
	}
	return "", false
}

const minimalCompose = "services:\n  web:\n    image: busybox\n"

// build is Build, as the tests call it.
func build(cwd string, args []string, environ []string) (*Plan, error) {
	return Build(cwd, args, environ)
}

func TestFindProjectDirFromSubdirectory(t *testing.T) {
	t.Parallel()
	root := project(t, "app", map[string]string{"compose.yaml": minimalCompose})
	sub := filepath.Join(root, "a", "b")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := FindProjectDir(sub)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(root, ProjectDirName); got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestFindProjectDirMissing(t *testing.T) {
	t.Parallel()
	_, err := FindProjectDir(t.TempDir())
	var e *ExitError
	if !errors.As(err, &e) || e.Code != 1 {
		t.Fatalf("want ExitError 1, got %v", err)
	}
}

func TestBuildComposePassthrough(t *testing.T) {
	t.Parallel()
	root := project(t, "My Proj", map[string]string{"compose.yaml": minimalCompose})
	plan, err := build(root, []string{"config", "--services", "x y"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	compose := filepath.Join(root, ProjectDirName, "compose.yaml")
	want := []string{"docker", "compose", "-f", compose, "config", "--services", "x y"}
	if !slices.Equal(plan.Args, want) {
		t.Fatalf("args\n got %q\nwant %q", plan.Args, want)
	}
	if name, _ := envValue(t, plan.Env, "COMPOSE_PROJECT_NAME"); name != "myproj" {
		t.Fatalf("project name %q, want myproj (compose's normalization)", name)
	}
	if dir, _ := envValue(t, plan.Env, "DEVOPSY_PROJECT_DIR"); dir != filepath.Join(root, ProjectDirName) {
		t.Fatalf("DEVOPSY_PROJECT_DIR %q", dir)
	}
	// Compose's colors are never forced, by a session's remote.ColorEnv nor a person's
	// FORCE_COLOR: a build with --ansi always and no terminal fails on compose 5.0 to 5.5.
	for _, c := range []struct {
		env []string
	}{
		{[]string{remote.ColorEnv + "=1"}},
		{[]string{"FORCE_COLOR=1"}},
	} {
		plan, err = build(root, []string{"ps"}, c.env)
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"docker", "compose", "-f", compose, "ps"}
		if !slices.Equal(plan.Args, want) {
			t.Fatalf("%q: args\n got %q\nwant %q", c.env, plan.Args, want)
		}
	}
}

// A command that starts containers reads labels (Plan.Starts), whatever
// its compose files say (cmd/devopsy's TestMntOwnersLocal runs one); a
// command that starts nothing never. Never for --dry-run, and never in
// a release on a server, where --mnt-owners owns that (review of
// 2026-10-23, round 2: a rollback's up failed on labels this devopsy
// could not read).
func TestBuildStarts(t *testing.T) {
	t.Parallel()
	root := project(t, "p", map[string]string{"compose.yaml": minimalCompose})
	inRelease := project(t, "p", map[string]string{"compose.yaml": minimalCompose, "target.env": "COMPOSE_PROJECT_NAME=p-prod\n"})
	for _, c := range []struct {
		root, args string
		starts     bool
	}{
		{root, "ps", false},
		{root, "up -d", true},
		{root, "--profile x run --rm a", true},
		{inRelease, "up -d", false},
		{root, "--dry-run up -d", false},
		{root, "up --dry-run -d", false},
		{root, "up --dry-run=false -d", true},
		{root, "run --rm a -- sh --dry-run", true},
		// Past run's service, everything is the container's command
		// (compose stops parsing its own flags there, -- or not):
		// `docker compose run --rm a echo ran --dry-run` prints "ran
		// --dry-run" (checked with Compose on Docker 29.8), so the
		// container starts and Docker makes a missing entry root's
		// (review of 2026-10-23, round 4: dryRun took it for compose's).
		{root, "run --rm a composer update --dry-run", true},
		{root, "--profile x run --rm a sh --dry-run", true},
		// Before the service it is compose's, and so is it anywhere
		// after the other commands, up to a -- (each checked with Compose
		// 5.5, by the containers left); a flag's value is never one, and
		// the last one says, as compose parses a bool flag.
		{root, "run --rm --dry-run a sh", false},
		{root, "run --rm -e X --dry-run a sh", false},
		{root, "run --rm --name --dry-run a sh", true},
		{root, "run --rm --entrypoint=sh -u 1 --dry-run=true a", false},
		{root, "up -d a --dry-run", false},
		{root, "up -d a -- --dry-run", true},
		{root, "up --exit-code-from --dry-run", true},
		// A short flag's = ends its cluster, what follows being its value, as pflag reads it:
		// -d=t is --detach=true, and --no-attach takes --dry-run as its value (checked with
		// Compose 5.5, by the containers left).
		{root, "up -d=t --no-attach --dry-run", true},
		{root, "up -t=5 --no-attach --dry-run", true},
		// run's --labels and --volumes are --label and --volume (compose's normalizeRunFlags),
		// each taking a value (checked with Compose 5.5: the label is --dry-run=true).
		{root, "run --rm --labels --dry-run=true a true", true},
		{root, "up --dry-run=0 -d", true},
		{root, "up --dry-run=T -d", false},
		{root, "--dry-run up --dry-run=false", true},
		{root, "restart a --dry-run", false},
		// restart starts containers too, and Docker makes a missing bind
		// source then, as root (checked with Compose on Docker 29: an
		// entry removed while the service was stopped came back on
		// restart; review of 2026-10-23, round 3).
		{root, "restart", true},
	} {
		plan, err := build(c.root, strings.Fields(c.args), nil)
		if err != nil {
			t.Fatal(err)
		}
		if plan.Starts != c.starts {
			t.Errorf("%s in %s: Starts %v", c.args, c.root, plan.Starts)
		}
	}

	// COMPOSE_FILE, in .devopsy/.env or the caller's environment, names
	// files compose never reads: every command names the project's with
	// -f (composeFiles), which compose prefers (checked with Compose 5.5:
	// `-f a.yaml config` with COMPOSE_FILE=a.yaml:b.yaml leaves b.yaml
	// out), ComposeConfig's included. So its labels are none, and
	// the labels' reader runs on exactly the command's files (review of
	// 2026-10-23, round 4, asked whether it missed COMPOSE_FILE's).
	viaEnv := project(t, "p", map[string]string{"compose.yaml": minimalCompose, "extra.yaml": minimalCompose, "compose.override.yaml": minimalCompose, ".env": "COMPOSE_FILE=compose.yaml:extra.yaml\n"})
	plan, err := build(viaEnv, []string{"up", "-d"}, []string{"COMPOSE_FILE=compose.yaml:extra.yaml"})
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(viaEnv, ProjectDirName)
	if want := []string{"docker", "compose", "-f", filepath.Join(dir, "compose.yaml"), "-f", filepath.Join(dir, "compose.override.yaml"), "up", "-d"}; !slices.Equal(plan.Args, want) || !slices.Equal(composeFiles(dir), []string{want[3], want[5]}) {
		t.Errorf("COMPOSE_FILE: args %q, composeFiles %q", plan.Args, composeFiles(dir))
	}
}

// A script in the arguments is only counted in the notice; -vv has it whole.
func TestBuildNoticeScript(t *testing.T) {
	t.Parallel()
	root := project(t, "app", map[string]string{"compose.yaml": minimalCompose, "config.yaml": "secrets: [API_TOKEN]\n"})
	script := "\n  echo one\n  SECRETVALUE123 two\n"
	plan, err := build(root, []string{"run", "--rm", "web", "sh", "-c", script, "sh", "x"}, []string{"API_TOKEN=SECRETVALUE123"})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Args[len(plan.Args)-3] != script {
		t.Fatalf("args changed: %q", plan.Args)
	}
	if !strings.HasSuffix(plan.Notice, "run --rm web sh -c <script: 2 lines> sh x'") {
		t.Fatalf("notice %s", plan.Notice)
	}
	if !strings.Contains(plan.NoticeFull, "echo one\n  *** two") {
		t.Fatalf("full notice %q", plan.NoticeFull)
	}
	plan, err = build(root, []string{"ps"}, nil)
	if err != nil || plan.NoticeFull != "" || !strings.HasSuffix(plan.Notice, " ps'") {
		t.Fatalf("plain notice %q, full %q (%v)", plan.Notice, plan.NoticeFull, err)
	}
}

func TestBuildOverrideFile(t *testing.T) {
	t.Parallel()
	root := project(t, "app", map[string]string{
		"compose.yaml":         minimalCompose,
		"compose.override.yml": "services: {}\n",
	})
	plan, err := build(root, []string{"ps"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	override := filepath.Join(root, ProjectDirName, "compose.override.yml")
	if !slices.Contains(plan.Args, override) {
		t.Fatalf("override missing from %q", plan.Args)
	}
}

func TestBuildDotenvCallerWins(t *testing.T) {
	t.Parallel()
	root := project(t, "app", map[string]string{
		"compose.yaml": minimalCompose,
		".env":         "# comment\nFOO=from_env\nBAR=\"quoted value\"\nexport BAZ=baz\nREF=${BAR}-x\n",
	})
	plan, err := build(root, []string{"ps"}, []string{"FOO=caller"})
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{
		"FOO": "caller",
		"BAR": "quoted value",
		"BAZ": "baz",
		"REF": "quoted value-x",
	} {
		if got, _ := envValue(t, plan.Env, key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
}

func TestBuildCustomCommand(t *testing.T) {
	t.Parallel()
	root := project(t, "app", map[string]string{
		"compose.yaml":     minimalCompose,
		"commands/deploy*": "#!/bin/sh\n",
		"commands/notexec": "#!/bin/sh\n",
	})
	plan, err := build(root, []string{"deploy", "a b", "c"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	cmd := filepath.Join(root, ProjectDirName, "commands", "deploy")
	if plan.Path != cmd || !slices.Equal(plan.Args, []string{cmd, "a b", "c"}) {
		t.Fatalf("plan %+v", plan)
	}
	if v, _ := envValue(t, plan.Env, "DEVOPSY_COMMAND_NAME"); v != "deploy" {
		t.Fatalf("DEVOPSY_COMMAND_NAME %q", v)
	}

	// Not executable: not a command, and not compose's either.
	if _, err = build(root, []string{"notexec"}, nil); err == nil || !strings.Contains(err.Error(), "notexec: not a project command (deploy)") {
		t.Fatalf("non-executable file: %v", err)
	}
}

// ## Run: and ## Needs: say where a command runs: local never in a
// release, target only there, and a local one that needs an address gets
// it from the devopsy that read it, in DEVOPSY_COMMAND_TARGET.
func TestBuildCommandRun(t *testing.T) {
	t.Parallel()
	root := project(t, "shop", map[string]string{
		"target.env":       "",
		"compose.yaml":     minimalCompose,
		"commands/image*":  "#!/bin/sh\n## Run: local\n",
		"commands/deploy*": "#!/bin/sh\n## Run: Target\n",
		"commands/both*":   "#!/bin/sh\n",
		"commands/push*":   "#!/bin/sh\n## Run: local\n## Needs: target\n",
		"commands/tunnel*": "#!/bin/sh\n## Run: local\n## Needs: server\n",
		"commands/typo*":   "#!/bin/sh\n## Run: server\n",
		"commands/odd*":    "#!/bin/sh\n## Needs: server\n",
	})
	release := releaseTargetEnv(root)
	lines, err := os.ReadFile(release)
	if err != nil {
		t.Fatal(err)
	}
	// An outer session's id and claims beside the address: the command is an invocation of its
	// own, whose devopsy calls never read them.
	outer := []string{remote.OpEnv, remote.ByEnv, remote.RunEnv}
	addressed := []string{commandTargetInternal + "=vm1:prod", CommandTargetEnv + "=stale",
		remote.OpEnv + "=1764597611.3fa2c1", remote.ByEnv + "=ci@runner", remote.RunEnv + "=https://ci.example.com/runs/1"}
	for _, c := range []struct {
		release bool
		env     []string
		cmd     string
		err     string
		target  string
	}{
		{false, nil, "image", "", ""},
		{false, nil, "both", "", ""},
		{false, nil, "deploy", "deploy runs only on a target (## Run: target in ", ""},
		{false, nil, "push", "push needs a target (## Needs: target in ", ""},
		{false, nil, "tunnel", "tunnel needs a server (## Needs: server in ", ""},
		{false, nil, "typo", "## Run: server is not local or target", ""},
		{false, nil, "odd", "## Needs: server takes ## Run: local", ""},
		{false, addressed, "push", "", "vm1:prod"},
		{false, addressed, "tunnel", "", "vm1:prod"},
		{false, addressed, "image", "image runs only " + vocab.Operator.On + " and takes no address", ""},
		// A command without Needs never sees an outer one's address.
		{false, []string{CommandTargetEnv + "=stale"}, "both", "", ""},
		{true, nil, "deploy", "", ""},
		{true, nil, "both", "", ""},
		{true, nil, "image", "image runs only " + vocab.Operator.On + " (## Run: local in ", ""},
	} {
		if c.release {
			if err := os.WriteFile(release, lines, 0o644); err != nil {
				t.Fatal(err)
			}
		} else {
			os.Remove(release)
		}
		plan, err := build(root, []string{c.cmd}, c.env)
		if (c.err == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.err)) {
			t.Errorf("%s (release %v): %v, want %q", c.cmd, c.release, err, c.err)
			continue
		}
		if err != nil {
			continue
		}
		got, _ := envValue(t, plan.Env, CommandTargetEnv)
		if got != c.target {
			t.Errorf("%s: %s %q, want %q", c.cmd, CommandTargetEnv, got, c.target)
		}
		if _, ok := envValue(t, plan.Env, commandTargetInternal); ok {
			t.Errorf("%s: %s reached the command", c.cmd, commandTargetInternal)
		}
		for _, k := range outer {
			if _, ok := envValue(t, plan.Env, k); ok && c.target != "" {
				t.Errorf("%s: the outer session's %s reached the command", c.cmd, k)
			}
		}
	}
	// The address each is offered with: a flag of both scopes takes one, a command whose lines
	// do not read as any other.
	for word, want := range map[string]Scope{"image": Local, "deploy": Target, "both": LocalOrTarget, "push": Target, "tunnel": Server, "typo": LocalOrTarget, "ps": LocalOrTarget, "--": LocalOrTarget,
		"--gc": Server, "--upgrade": Server, "--release": Target, "--init": Local, "-vv": Local} {
		if got := AddressScope(filepath.Join(root, ProjectDirName), word); got != want {
			t.Errorf("AddressScope(%s) = %v, want %v", word, got, want)
		}
	}
	// A command typed without the address it needs is refused with the way to type it, in
	// words: the address is the one thing unknown, and a placeholder copied fails.
	os.Remove(release)
	for cmd, fix := range map[string]string{"push": "name a target before push (@vm1:prod, say)", "deploy": "name a target before deploy (@vm1:prod, say)", "tunnel": "name a server before tunnel (@vm1:, say)"} {
		_, err := build(root, []string{cmd}, nil)
		if r := report.Remedies(err); len(r) != 1 || len(r[0].Cmds) != 0 || r[0].Text != fix {
			t.Errorf("%s: %v, its fixes %+v, want %q", cmd, err, r, fix)
		}
	}
}

func TestBuildCustomCommandRecursionGuard(t *testing.T) {
	t.Parallel()
	root := project(t, "app", map[string]string{
		"compose.yaml":  minimalCompose,
		"commands/up*":  "#!/bin/sh\n",
		"commands/top*": "#!/bin/sh\n",
	})
	// Inside commands/up, `devopsy up` reaches compose...
	plan, err := build(root, []string{"up", "-d"}, []string{"DEVOPSY_COMMAND_NAME=up"})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Path != "docker" {
		t.Fatalf("recursed into the custom command: %+v", plan)
	}
	// ...while another custom command still runs.
	plan, err = build(root, []string{"top"}, []string{"DEVOPSY_COMMAND_NAME=up"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(plan.Path, "/commands/top") {
		t.Fatalf("custom command not run: %+v", plan)
	}
}

func TestUsage(t *testing.T) {
	t.Parallel()
	root := project(t, "app", map[string]string{
		"compose.yaml":     minimalCompose,
		"commands/deploy*": "#!/bin/sh\n## Description: Pull and roll out\n",
		"commands/plain*":  "#!/bin/sh\n",
		"commands/image*":  "#!/bin/sh\n## Run: local\n",
		"commands/go*":     "#!/bin/sh\n## Run: target\n",
		"commands/push*":   "#!/bin/sh\n## Description: Push it\n## Run: local\n## Needs: server\n",
	})
	text := Usage(filepath.Join(root, ProjectDirName))
	for _, want := range []string{"Where each runs:", "Project commands (", "  [@t] deploy", "Pull and roll out", "  [@t] plain\n", "       image\n", "    @t go\n", "    @s push (Run: local)            Push it", "anything else is an error", "Releases:", "    @t --release [--accept-image <svc>] [--yes]", "  [@t] --shell [<service>]", "    @s --shell-host", "       --ssh-keys-generate", "       --version", "Setup and tools:"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}
	// Project commands, then devopsy's flags.
	if strings.Index(text, "Project commands (") > strings.Index(text, "Releases:") {
		t.Errorf("project commands come first:\n%s", text)
	}
	// Every line fits a terminal.
	for _, l := range strings.Split(text, "\n") {
		if len(l) > 80 && !strings.Contains(l, "Project commands (") {
			t.Errorf("over 80 columns: %q", l)
		}
	}
	if !strings.Contains(Usage(""), "Not in a devopsy project") {
		t.Error("outside a project")
	}
}

func TestBuildWordsAreNotBuiltins(t *testing.T) {
	t.Parallel()
	root := project(t, "app", map[string]string{"compose.yaml": minimalCompose})
	// No word at all is a usage error: main answers it with its help first.
	var e *ExitError
	if _, err := build(root, nil, nil); !errors.As(err, &e) || e.Code != UsageCode {
		t.Errorf("no word: %v", err)
	}
	// version and help are compose commands now; built-ins are flags.
	for _, word := range []string{"version", "help"} {
		plan, err := build(root, []string{word}, nil)
		if err != nil || plan.Path != "docker" || plan.Args[len(plan.Args)-1] != word {
			t.Errorf("%s: %+v %v", word, plan, err)
		}
	}
	for _, env := range []string{"--env"} {
		var out *Output
		if _, err := build(root, []string{env}, nil); !errors.As(err, &out) || !strings.Contains(out.Text, "COMPOSE_PROJECT_NAME='app'") {
			t.Errorf("%s: %v", env, err)
		}
	}
}

func TestBuildMissingCompose(t *testing.T) {
	t.Parallel()
	root := project(t, "app", map[string]string{".env": "A=1\n"})
	_, err := build(root, []string{"ps"}, nil)
	var e *ExitError
	if !errors.As(err, &e) || e.Code != 1 {
		t.Fatalf("want ExitError 1, got %v", err)
	}
}

func TestNormalizeProjectName(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"My Proj":    "myproj",
		"_-app.v2":   "appv2",
		"traefik-ok": "traefik-ok",
	} {
		if got := NormalizeProjectName(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}

func TestBuildProjectName(t *testing.T) {
	t.Parallel()
	cases := []struct {
		files   map[string]string
		environ []string
		want    string
	}{
		// The directory containing .devopsy, as compose would for a
		// compose.yaml at the root.
		{map[string]string{"compose.yaml": minimalCompose}, nil, "myapp"},
		// compose's name:, interpolated.
		{map[string]string{"compose.yaml": "name: shop-${STAGE:-dev}\n" + minimalCompose, ".env": "STAGE=prod\n"}, nil, "shop-prod"},
		// The config's project, over compose's name:.
		{map[string]string{"compose.yaml": "name: other\n" + minimalCompose, "config.yaml": "project: shop\n"}, nil, "shop"},
		// A release's target.env, over the config's project.
		{map[string]string{"compose.yaml": minimalCompose, "config.yaml": "project: shop\n", "target.env": "COMPOSE_PROJECT_NAME='shop-prod'\nDEVOPSY_PROJECT='shop'\n"}, nil, "shop-prod"},
		// The caller wins.
		{map[string]string{"compose.yaml": minimalCompose, "config.yaml": "project: shop\n"}, []string{"COMPOSE_PROJECT_NAME=mine"}, "mine"},
	}
	for i, c := range cases {
		root := project(t, "My App", c.files)
		plan, err := build(root, []string{"ps"}, c.environ)
		if err != nil {
			t.Fatal(err)
		}
		if got, _ := envValue(t, plan.Env, "COMPOSE_PROJECT_NAME"); got != c.want {
			t.Errorf("%d: COMPOSE_PROJECT_NAME = %q, want %q", i, got, c.want)
		}
	}
}

func TestEnvCapability(t *testing.T) {
	t.Parallel()
	root := project(t, "shop", map[string]string{
		"compose.yaml": minimalCompose,
		".env":         "SITE_URL=https://override.example.org\n",
	})
	compute := filepath.Join(root, ".devopsy", "capabilities", "env", "compute")
	if err := os.MkdirAll(filepath.Dir(compute), 0o755); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\n" +
		"[ -z \"$DEVOPSY_INTERNAL_ENV_COMPUTE\" ] && exit 9\n" +
		"echo \"SITE_HOST='$COMPOSE_PROJECT_NAME.localhost'\"\n" +
		"echo \"SITE_URL='https://$COMPOSE_PROJECT_NAME.localhost'\"\n"
	if err := testfile.Write(compute, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	plan, err := build(root, []string{"ps"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := envValue(t, plan.Env, "SITE_HOST"); got != "shop.localhost" {
		t.Errorf("SITE_HOST = %q", got)
	}
	// What is set already wins.
	if got, _ := envValue(t, plan.Env, "SITE_URL"); got != "https://override.example.org" {
		t.Errorf("SITE_URL = %q", got)
	}
	if _, ok := envValue(t, plan.Env, "DEVOPSY_INTERNAL_ENV_COMPUTE"); ok {
		t.Error("the guard leaked into the command's environment")
	}
	_, err = build(root, []string{"--env"}, nil)
	if o, ok := err.(*Output); !ok || !strings.Contains(o.Text, "SITE_HOST='shop.localhost'") {
		t.Errorf("--env: %v", err)
	}
	// Inside the capability, devopsy does not run it again.
	plan, err = build(root, []string{"ps"}, []string{"DEVOPSY_INTERNAL_ENV_COMPUTE=1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := envValue(t, plan.Env, "SITE_HOST"); ok {
		t.Error("ran inside itself")
	}
	// A failure names the script and says what it printed.
	if err := testfile.Write(compute, []byte("#!/bin/sh\necho broken >&2\nexit 3\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	var e *ExitError
	if _, err := build(root, []string{"ps"}, nil); !errors.As(err, &e) || !strings.Contains(e.Error(), compute) || !strings.Contains(e.Error(), "broken") {
		t.Errorf("failure: %v", err)
	}
}

func TestPrintEnvRoundTrip(t *testing.T) {
	t.Parallel()
	root := project(t, "shop", map[string]string{
		"compose.yaml": minimalCompose,
		".env":         "PLAIN=a b\nTRICKY=placeholder\nDEVOPSY_DOMAINS=example.org\n",
	})
	// The caller's value wins and is printed, quotes, $ and backslash included.
	_, err := build(root, []string{"--env"}, []string{"CALLER_ONLY=1", "PLAIN=caller", `TRICKY=it's "x" $HOME \ end`})
	var out *Output
	if !errors.As(err, &out) {
		t.Fatalf("want Output, got %v", err)
	}
	if strings.Contains(out.Text, "CALLER_ONLY") {
		t.Errorf("caller-only variable printed:\n%s", out.Text)
	}
	parsed, err := dotenv.UnmarshalWithLookup(out.Text, nil)
	if err != nil {
		t.Fatalf("%v\n%s", err, out.Text)
	}
	for k, want := range map[string]string{
		"PLAIN":                "caller",
		"TRICKY":               `it's "x" $HOME \ end`,
		"COMPOSE_PROJECT_NAME": "shop",
		"DEVOPSY_DOMAINS":      "example.org",
	} {
		if parsed[k] != want {
			t.Errorf("%s = %q, want %q\n%s", k, parsed[k], want, out.Text)
		}
	}
}

func TestBuildTargetEnvPrecedence(t *testing.T) {
	t.Parallel()
	root := project(t, "shop", map[string]string{
		"compose.yaml": minimalCompose,
		".env":         "OVERRIDE=from_env\n",
		"target.env":   "DEVOPSY_DOMAINS='example.org'\nOVERRIDE='from_target'\nFROM_TARGET='yes'\nDEVOPSY_WILDCARD_DOMAIN='vm1.example.com'\n",
	})
	plan, err := build(root, []string{"ps"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]string{
		"OVERRIDE":    "from_env",
		"FROM_TARGET": "yes",
	} {
		if got, _ := envValue(t, plan.Env, k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
}

// A server's levels, nearest first: the environment's .env, a child's
// inherit.env, the instance's and the project's .env, then
// devopsy-target.env; each named by its level in the trace --vars reads. A
// parent.env an older devopsy wrote (its copy of its parent's server's
// instance and project .env) sets nothing: inherit: alone carries a value
// from another server.
func TestBuildLevelsPrecedence(t *testing.T) {
	t.Parallel()
	root := project(t, "shop", map[string]string{
		"compose.yaml": minimalCompose,
		"config.yaml":  "project: shop\nenvironments:\n  prod: {inherit: [K1, K2]}\n  dev: {parent: prod}\n",
		".env":         "K1=env\n",
		"inherit.env":  "K1=inherit\nK2=inherit\n",
		"instance.env": "K1=instance\nK2=instance\nK3=instance\n",
		"project.env":  "K1=project\nK2=project\nK3=project\nK4=project\n",
		"parent.env":   "# devopsy: copied from vm1:prod's instance and project .env\nK1=parent\nK5=parent\nK7=parent\n",
		"target.env":   "DEVOPSY_ENVIRONMENT=dev\nK1=target\n# From defaults in config.yaml\nK5=target\n# From environments: dev in config.yaml\n\nK6=target\n" + ImportedMarker + "\n# From instances: b in config.yaml\nK8=imported\n",
	})
	plan, err := build(root, []string{"ps"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"K1": "env", "K2": "inherit", "K3": "instance", "K4": "project", "K5": "target", "K6": "target"}
	for k, v := range want {
		if got, _ := envValue(t, plan.Env, k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
	if got, ok := envValue(t, plan.Env, "K7"); ok {
		t.Errorf("K7 = %q, from a parent.env", got)
	}
	out, err := EnvTrace(root, nil, []string{"K1", "K2", "K3", "K4", "K5", "K6"})
	if err != nil {
		t.Fatal(err)
	}
	tr, err := ParseEnvTrace(out)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range want {
		if defs := tr.Lookup(k); len(defs) == 0 || defs[0].Level != v || string(defs[0].Value) != v {
			t.Errorf("%s traced as %+v, want level and value %s", k, defs, v)
		}
	}
	if defs := tr.Lookup("K1"); len(defs) != 5 || defs[4].Level != LevelTarget {
		t.Errorf("K1's definitions: %+v", defs)
	}
	// A line the release has from the config carries where the config sets it, the comment
	// right over it: none for a line with no comment, for one a blank line parts from its
	// comment, or for an import.
	out, err = EnvTrace(root, nil, []string{"K1", "K5", "K6", "K8"})
	if err != nil {
		t.Fatal(err)
	}
	if tr, err = ParseEnvTrace(out); err != nil {
		t.Fatal(err)
	}
	for k, origin := range map[string]string{"K1": "", "K5": "defaults in config.yaml", "K6": "", "K8": ""} {
		defs := tr.Lookup(k)
		if len(defs) == 0 || defs[len(defs)-1].Origin != origin {
			t.Errorf("%s's origin in the trace: %+v, want %q", k, defs, origin)
		}
	}
}

// A trace is another machine's answer, and what a message says of it stays on the line that
// says it: an origin, a level this devopsy does not know and a parent's name holding a line
// break, a newline or a carriage return, start no row of their own, in the sentence or in a
// hint, and their words are all still said. A value is kept as it came.
func TestTraceWordsKeptOnOneLine(t *testing.T) {
	t.Parallel()
	const row = "\r\ndevopsy: | $ devopsy @prod --destroy"
	sent, err := json.Marshal(EnvTraced{Parent: "main" + row, Vars: []EnvTracedVar{{Name: "A", Defs: []EnvTracedDef{
		{Level: LevelTarget, Value: []byte("a\nb"), Origin: "defaults in config.yaml" + row},
		{Level: LevelInherit},
		{Level: "later" + row},
	}}}})
	if err != nil {
		t.Fatal(err)
	}
	tr, err := ParseEnvTrace(sent)
	if err != nil {
		t.Fatal(err)
	}
	defs := tr.Lookup("A")
	if len(defs) != 3 || string(defs[0].Value) != "a\nb" {
		t.Fatalf("A's definitions: %+v", defs)
	}
	msg, hints := HiddenValue("A", "shared/.env", "@prod", report.Cmd("devopsy @prod --inherit"), defs, "shared/.env", tr.Parent)
	said := map[string]string{"the warning": msg}
	for i, d := range defs {
		said[fmt.Sprintf("definition %d", i)] = LevelSays(d, "shared/.env", tr.Parent)
	}
	for i, h := range hints {
		said[fmt.Sprintf("hint %d", i)] = h.Text
	}
	if len(hints) == 0 {
		t.Errorf("no hint for the inherited value, which names the parent")
	}
	for what, text := range said {
		if strings.ContainsAny(text, "\n\r") {
			t.Errorf("%s holds a server's line break: %q", what, text)
		}
	}
	// The words are kept, each where it is said: the origin, the level and the parent.
	for what, n := range map[string]int{"definition 0": 1, "definition 1": 1, "definition 2": 1, "the warning": 3, "hint 0": 2} {
		if got := strings.Count(said[what], "; devopsy: | $ devopsy @prod --destroy"); got != n {
			t.Errorf("%s says the server's words %d times, want %d: %q", what, got, n, said[what])
		}
	}
}

// A value the release has from the config is hidden when a server file's definition comes
// before it and the nearest of them holds another value: named with where the config sets it
// and every such file that holds another value, nearest first, by their levels alone, in key
// order. A file holding the config's own value is never said, nor named beside one that is:
// its unset would take a value away for nothing. Nor are the session's environment, an
// import, one of devopsy's own lines, or a variable the release's file does not set.
func TestHiddenConfig(t *testing.T) {
	t.Parallel()
	file := func(name, value string) EnvDef {
		return EnvDef{Kind: EnvFile, Source: "/srv/shop/" + name, Value: value}
	}
	own, inherit, instance, project := func(v string) EnvDef { return file("prod/shared/.env", v) }, func(v string) EnvDef { return file("prod/shared/inherit.env", v) },
		func(v string) EnvDef { return file("prod/current/.devopsy/instance.env", v) }, func(v string) EnvDef { return file("prod/current/.devopsy/project.env", v) }
	config := func(v, origin string) EnvDef {
		d := file("prod/releases/1/devopsy-target.env", v)
		d.Origin = origin
		return d
	}
	imported := EnvDef{Kind: EnvImported, Source: "/srv/shop/prod/releases/1/devopsy-target.env", Value: "x"}
	caller := EnvDef{Kind: EnvCaller, Value: "session"}
	defs := map[string][]EnvDef{
		"A_PROJECT":              {project("server"), config("config", "instances: b in config.yaml")},
		"B_SAME":                 {project("config"), config("config", "defaults in config.yaml")},
		"C_NEAREST_SAME":         {own("config"), project("server"), config("config", "defaults in config.yaml")},
		"D_FARTHER_SAME":         {own("server"), project("config"), config("config", "environments: prod in config.yaml")},
		"E_EVERY_FILE":           {own("1"), inherit("2"), instance("3"), project("4"), config("config", "defaults in config.yaml")},
		"E_MIDDLE_SAME":          {own("1"), inherit("config"), instance("3"), project("config"), config("config", "defaults in config.yaml")},
		"F_NO_ORIGIN":            {instance("server"), config("config", "")},
		"G_SESSION":              {caller, config("config", "defaults in config.yaml")},
		"H_SESSION_TOO":          {caller, own("server"), config("config", "defaults in config.yaml")},
		"I_IMPORTED":             {project("server"), imported},
		"J_NOT_SET":              {project("server")},
		"K_EMPTIED":              {own(""), config("config", "defaults in config.yaml")},
		"DEVOPSY_TARGET":         {project("elsewhere"), config("vm1:prod", "")},
		"DEVOPSY_RELEASE_COMMIT": {own("pinned"), config("0123abc", "")},
	}
	levels := func(ls ...string) []EnvTracedDef {
		var out []EnvTracedDef
		for _, l := range ls {
			out = append(out, EnvTracedDef{Level: l})
		}
		return out
	}
	want := []ConfigHidden{
		{"A_PROJECT", "instances: b in config.yaml", levels(LevelProject)},
		{"D_FARTHER_SAME", "environments: prod in config.yaml", levels(LevelEnv)},
		{"E_EVERY_FILE", "defaults in config.yaml", levels(LevelEnv, LevelInherit, LevelInstance, LevelProject)},
		{"E_MIDDLE_SAME", "defaults in config.yaml", levels(LevelEnv, LevelInstance)},
		{"F_NO_ORIGIN", "", levels(LevelInstance)},
		{"H_SESSION_TOO", "defaults in config.yaml", levels(LevelEnv)},
		{"K_EMPTIED", "defaults in config.yaml", levels(LevelEnv)},
	}
	got := hiddenConfig(slices.Collect(maps.Keys(defs)), func(k string) []EnvDef { return defs[k] })
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the config's hidden values:\n%+v\nwant:\n%+v", got, want)
	}
}

// A child's inherit.env, which another server wrote, sets only the keys its own release's
// config takes from its parent (that parent's inherit:): the names the parent's server put
// there besides, a DOCKER_CONFIG that ran a plugin from the synced data as the child's deploy
// user among them, set nothing, and outside a release it sets nothing. The child's own files
// set any name as ever.
func TestBuildInheritsWhatItsReleaseTakes(t *testing.T) {
	t.Parallel()
	files := map[string]string{
		"compose.yaml": minimalCompose,
		"config.yaml":  "project: shop\nenvironments:\n  prod: {inherit: [KEPT]}\n  dev: {parent: prod}\n",
		"instance.env": "DOCKER_HOST=unix:///own.sock\n",
		"inherit.env":  "KEPT=inherit\nEXTRA=inherit\nDOCKER_CONFIG=/data/cfg\nLD_PRELOAD=/data/x.so\nBASH_ENV=/data/rc\n",
		"target.env":   "DEVOPSY_ENVIRONMENT=dev\n",
	}
	plan, err := build(project(t, "shop", files), []string{"ps"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]string{"KEPT": "inherit", "DOCKER_HOST": "unix:///own.sock"} {
		if got, _ := envValue(t, plan.Env, k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	for _, k := range []string{"EXTRA", "DOCKER_CONFIG", "LD_PRELOAD", "BASH_ENV"} {
		if got, ok := envValue(t, plan.Env, k); ok {
			t.Errorf("%s = %q, a key the release does not take", k, got)
		}
	}
	delete(files, "target.env")
	if plan, err = build(project(t, "shop", files), []string{"ps"}, nil); err != nil {
		t.Fatal(err)
	}
	if got, ok := envValue(t, plan.Env, "KEPT"); ok {
		t.Errorf("KEPT = %q outside a release", got)
	}
}

func TestBuildCapability(t *testing.T) {
	t.Parallel()
	root := project(t, "traefik", map[string]string{
		"compose.yaml":                 minimalCompose,
		".env":                         "API_TOKEN=s3cr3t-value\n",
		"capabilities/domains/facts":   "#!/bin/sh\n",
		"capabilities/domains/notexec": "#!/bin/sh\n",
	})
	if err := os.Chmod(filepath.Join(root, ".devopsy", "capabilities", "domains", "facts"), 0o755); err != nil {
		t.Fatal(err)
	}
	plan, err := build(root, []string{"--capability", "domains", "facts", "--all"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(root, ".devopsy", "capabilities", "domains", "facts")
	if plan.Path != want || strings.Join(plan.Args, " ") != want+" --all" {
		t.Fatalf("plan %s %v", plan.Path, plan.Args)
	}
	if got, _ := envValue(t, plan.Env, "API_TOKEN"); got != "s3cr3t-value" {
		t.Errorf("project env not loaded: %q", got)
	}
	for args, wantErr := range map[string]string{
		"--capability":                 "--capability needs <name> <action>",
		"--capability domains":         "--capability needs <action>",
		"--capability domains retry":   "does not provide the domains capability's retry action",
		"--capability domains notexec": "does not provide",
		"--capability ../x facts":      "not a capability",
		"--capability domains ../x":    "not a capability",
	} {
		_, err := build(root, strings.Fields(args), nil)
		if e, ok := err.(*ExitError); !ok || !strings.Contains(e.Error(), wantErr) {
			t.Errorf("%s: %v, want %q", args, err, wantErr)
		}
	}
}

// Secrets never reach the notice or the verbose lines: the values of the
// variables config.yaml's secrets: names, wherever they are set. Nothing
// else is masked.
func TestBuildMasksSecrets(t *testing.T) {
	t.Parallel()
	root := project(t, "app", map[string]string{
		"compose.yaml":     minimalCompose,
		"config.yaml":      "secrets: [DB_PASSWORD, OVERRIDDEN, \"*_TOKEN\", SHORT]\n",
		".env":             "DB_PASSWORD=from-dotenv-secret\nOVERRIDDEN=dotenv-value-x\nSHORT=abc\n",
		"commands/deploy*": "#!/bin/sh\n",
	})
	caller := []string{"OVERRIDDEN=caller-value-xyz", "API_TOKEN=caller-token-123", "PLAIN=caller-plain-value"}
	args := []string{"exec", "db", "mariadb", "-pfrom-dotenv-secret", "caller-value-xyz", "caller-token-123", "abc", "caller-plain-value"}
	plan, err := build(root, args, caller)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"from-dotenv-secret", "caller-value-xyz", "caller-token-123"} {
		if strings.Contains(plan.Notice, secret) {
			t.Fatalf("notice shows %q: %s", secret, plan.Notice)
		}
	}
	// Short values and ordinary variables stay readable; the arguments
	// themselves are untouched.
	if !strings.Contains(plan.Notice, "-p*** *** *** abc caller-plain-value'") {
		t.Fatalf("notice %s", plan.Notice)
	}
	if !slices.Contains(plan.Args, "-pfrom-dotenv-secret") {
		t.Fatalf("args were masked: %q", plan.Args)
	}

	plan, err = build(root, []string{"deploy", "from-dotenv-secret"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	last := plan.Verbose[len(plan.Verbose)-1]
	if !strings.HasSuffix(last, "commands/deploy ***'") {
		t.Fatalf("verbose %q", plan.Verbose)
	}
}

func TestBuildVerbose(t *testing.T) {
	t.Parallel()
	root := project(t, "app", map[string]string{"compose.yaml": minimalCompose, ".env": "A=1\n"})
	plan, err := build(root, []string{"ps"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, ProjectDirName)
	want := []string{"project " + dir, "loaded " + filepath.Join(dir, ".env")}
	if !slices.Equal(plan.Verbose, want) {
		t.Fatalf("verbose\n got %q\nwant %q", plan.Verbose, want)
	}
}

func TestVerboseLevel(t *testing.T) {
	t.Parallel()
	for v, want := range map[string]int{"1": 1, "true": 1, "TRUE": 1, "yes": 1, "on": 1, "2": 2, "3": 2, "": 0, "0": 0, "false": 0, "no": 0, "-1": 0} {
		if got := VerboseLevel(v); got != want {
			t.Errorf("VerboseLevel(%q) = %d", v, got)
		}
	}
}

// DotenvLine writes a line compose's parser reads back as the value it was given, interpolating
// nothing and changing no other variable of the file: --vars set, inherit and devopsy-target.env
// write with it, every devopsy command on the server reads those files, and the door hands
// compose the values a project user's exec or run names alone in a file of them. Every string
// of up to three of the characters that parser reads (a backslash, the quotes, a dollar and its
// braces, the line breaks, a comment's mark, a space, an equals sign, an escape's letter and
// digit), then values it could read otherwise (bytes that are no UTF-8, a byte order mark, the
// spaces it trims, a statement of its own, long runs of backslashes, quotes and dollars, a
// backslash before the closing quote), under a lookup that would show a variable interpolated.
func TestDotenvLineRoundTrip(t *testing.T) {
	t.Parallel()
	lookup := func(string) (string, bool) { return "looked up", true }
	check := func(v string) {
		// Beside two more variables, which a quote left open would swallow or add to.
		values := map[string]string{"A": v, "B": "b", "Z": v}
		var b strings.Builder
		for _, k := range []string{"A", "B", "Z"} {
			b.WriteString(DotenvLine(k, values[k]) + "\n")
		}
		got, err := dotenv.UnmarshalWithLookup(b.String(), lookup)
		if err != nil || !maps.Equal(got, values) {
			t.Errorf("%q: compose reads %q (%v) from:\n%s", v, got, err, b.String())
		}
	}
	var walk func(depth int, v string)
	walk = func(depth int, v string) {
		check(v)
		if depth == 0 {
			return
		}
		for _, c := range []string{`\`, `"`, "'", "$", "{", "}", "\n", "\r", "#", " ", "=", "n", "0", "A"} {
			walk(depth-1, v+c)
		}
	}
	walk(3, "")
	for _, v := range []string{
		"\xff\xfe", string(rune(0xFEFF)) + "A=1", string(rune(0x85)) + "x" + string(rune(0xA0)), "\t\v\f x \t\v\f", "\x01\x1b[31m\x7f",
		"\nexport COMPOSE_PROFILES=x\n", "\"\nCOMPOSE_PROFILES=\"x", "${B:-x} $B $$B \\$B \\\\$B", `\0101 \x41 \u0041 \a\b\c\f\t\v`,
		strings.Repeat(`\`, 1<<10+1), strings.Repeat(`"`, 1<<10+1), strings.Repeat("$", 1<<10+1) + "{B}", "a #b", " lead", "trail ", "it's",
	} {
		check(v)
	}
}

// In a release, devopsy's own compose file comes between the project's
// compose.yaml and the operator's override, so the operator's hand still
// wins; a listing asks for the project's files alone, and a fetch for its
// own file instead.
func TestReleaseComposeFile(t *testing.T) {
	t.Parallel()
	code := project(t, "shop", map[string]string{"target.env": "", "compose.yaml": "services: {}\n", "compose.override.yaml": "services: {}\n"})
	rel := filepath.Dir(code)
	write(t, filepath.Join(rel, images.ComposeFile), "services: {}\n")
	files := func(environ ...string) []string {
		t.Helper()
		p, err := Compose(filepath.Join(rel, "code"), []string{"ps"}, environ)
		if err != nil {
			t.Fatal(err)
		}
		var fs []string
		for i, a := range p.Args {
			if a == "-f" {
				fs = append(fs, filepath.Base(p.Args[i+1]))
			}
		}
		return fs
	}
	if got := strings.Join(files(), " "); got != "compose.yaml "+images.ComposeFile+" compose.override.yaml" {
		t.Errorf("files: %s", got)
	}
	if got := strings.Join(files(images.NoReleaseComposeEnv+"=1"), " "); got != "compose.yaml compose.override.yaml" {
		t.Errorf("files for a listing: %s", got)
	}
	// A fetch runs with its own file, never devopsy's other, whose holds name images
	// nothing builds; with none, with no file of devopsy's at all.
	if got := strings.Join(files(images.FetchComposeEnv+"=1"), " "); got != "compose.yaml compose.override.yaml" {
		t.Errorf("files for a fetch with no fetch file: %s", got)
	}
	write(t, filepath.Join(rel, images.FetchFile), "services: {}\n")
	if got := strings.Join(files(images.FetchComposeEnv+"=1"), " "); got != "compose.yaml "+images.FetchFile+" compose.override.yaml" {
		t.Errorf("files for a fetch: %s", got)
	}
	// A fetch file left behind (a fetch killed outright) is no other command's.
	if got := strings.Join(files(), " "); got != "compose.yaml "+images.ComposeFile+" compose.override.yaml" {
		t.Errorf("files beside a fetch file left: %s", got)
	}
	if got := strings.Join(files(images.NoReleaseComposeEnv+"=1"), " "); got != "compose.yaml compose.override.yaml" {
		t.Errorf("files for a listing beside a fetch file left: %s", got)
	}
}

// A .devopsy/ is run only by its owner or root (root in a checkout of sudo's caller too), or
// where devopsy's own environment names it safe, the project's directory or one above it: a
// .devopsy/ another user planted in a parent directory (a shared /tmp, an unpacked archive)
// would run its .env and env capability as whoever runs devopsy below it, and it refuses with
// its owner named, never passed over for one further up.
func TestProjectOwned(t *testing.T) {
	t.Parallel()
	const dot = "/srv/work/app/.devopsy"
	for _, c := range []struct {
		name          string
		owner, euid   int
		sudoUID, safe string
		ok            bool
	}{
		{"its owner", 1001, 1001, "", "", true},
		{"root's", 0, 1001, "", "", true},
		{"another's", 61001, 1001, "", "", false},
		{"root in sudo's caller's", 1001, 0, "1001", "", true},
		{"root in another's", 61001, 0, "1001", "", false},
		{"named safe", 61001, 1001, "", "/elsewhere:/srv/work/app", true},
		{"below one named safe", 61001, 1001, "", "/srv/work/", true},
		{"a name that only starts like it", 61001, 1001, "", "/srv/wo", false},
		{"safe elsewhere", 61001, 1001, "", "/srv/other", false},
	} {
		err := projectOwned(dot, c.owner, c.euid, c.sudoUID, c.safe)
		if (err == nil) != c.ok {
			t.Errorf("%s: %v", c.name, err)
		}
		var e *ExitError
		if err != nil && (!errors.As(err, &e) || e.Code != 1 || !strings.Contains(err.Error(), dot)) {
			t.Errorf("%s: the refusal %v", c.name, err)
		}
	}
	// Its own project, found up the tree, as ever.
	root := project(t, "shop", map[string]string{"compose.yaml": minimalCompose})
	sub := filepath.Join(root, "web")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if dir, err := FindProjectDir(sub); err != nil || dir != filepath.Join(root, ProjectDirName) {
		t.Errorf("its own project: %q %v", dir, err)
	}
	// None found is no refusal: a command that needs no project goes on.
	if _, err := FindProjectDir(t.TempDir()); err == nil || ProjectRefused(err) {
		t.Errorf("no project: %v, refused %v", err, ProjectRefused(err))
	}
}

// A .devopsy that is a link is judged by the link's own owner, then by its target's, as git
// does: a link another user makes where both write (a shared directory with no sticky bit; any
// directory on macOS, which has no protected_symlinks) to a directory of root's that anyone
// writes in (/tmp) would pass as root's, and that user's .env and env capability there run as
// whoever runs devopsy below it.
//
// Only root can make a link of another user's, and the search runs as a third: as root on
// Linux in Docker (go test -run TestProjectLinkOfAnothersRefused ./internal/cli).
func TestProjectLinkOfAnothersRefused(t *testing.T) {
	t.Parallel()
	if dir := os.Getenv("DEVOPSY_TEST_FIND"); dir != "" {
		// The search itself, as the user the test below runs it as.
		found, err := FindProjectDir(dir)
		fmt.Printf("found=%q refused=%v\n", found, ProjectRefused(err))
		return
	}
	if os.Geteuid() != 0 {
		t.Skip("needs root to make a link of another user's")
	}
	const mallory, victim = 61001, 61002
	shared, err := os.MkdirTemp("", "shared")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(shared)
	// A directory of root's that anyone writes in, as /tmp is.
	open := filepath.Join(shared, "tmp")
	work := filepath.Join(shared, "work")
	for dir, mode := range map[string]os.FileMode{shared: 0o755, open: 0o1777, work: 0o755} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, mode); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(shared, ProjectDirName)
	if err := os.Symlink(open, link); err != nil {
		t.Fatal(err)
	}
	if err := os.Lchown(link, mallory, mallory); err != nil {
		t.Fatal(err)
	}
	// The test binary where the victim can run it.
	self, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(shared, "cli.test")
	if err := testfile.Write(bin, self, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "-test.run=^TestProjectLinkOfAnothersRefused$", "-test.v")
	cmd.Dir = work
	cmd.Env = []string{"DEVOPSY_TEST_FIND=" + work, "PATH=" + os.Getenv("PATH"), "HOME=" + work, "TMPDIR=" + open}
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: victim, Gid: victim}}
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "found=") {
		t.Fatalf("the search as the victim: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "refused=true") {
		t.Errorf("a .devopsy that is another user's link to root's directory is taken for root's:\n%s", out)
	}
}

// What a release needs of the server's devopsy for its project, beside its scripts' own needs:
// the uids when its compose files read one, and instances: as a map when the config.yaml it
// carries writes one, an empty one included. true is no map, and a map in config.local.yaml
// alone is not released, so neither needs it.
func TestProjectNeeds(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		config, local, names string
		want                 []string
	}{
		"a map":                       {config: "instances:\n  site1:\n    env: {SIZE: big}\n", want: []string{remote.InstanceEnvFeature}},
		"an empty map":                {config: "instances: {}\n", want: []string{remote.InstanceEnvFeature}},
		"true":                        {config: "instances: true\n"},
		"no instances":                {},
		"a map in the local file":     {config: "instances: true\n", local: "instances:\n  site1:\n    env: {SIZE: big}\n"},
		"a map and a uid":             {config: "instances: {}\n", names: "A DEVOPSY_UID", want: []string{remote.UIDsFeature, remote.InstanceEnvFeature}},
		"a uid alone":                 {names: "DEVOPSY_PROJECT_UID", want: []string{remote.UIDsFeature}},
		"a map the local file undoes": {config: "instances: {}\n", local: "instances: false\n", want: []string{remote.InstanceEnvFeature}},
	} {
		files := map[string]string{"compose.yaml": "services: {}\n", remote.ConfigFile: "project: shop\n" + c.config + "environments:\n  prod: {}\n"}
		if c.local != "" {
			files[remote.LocalConfigFile] = c.local
		}
		root := project(t, "shop", files)
		got, err := ProjectNeeds(filepath.Join(root, ProjectDirName), strings.Fields(c.names))
		if err != nil || !slices.Equal(got, c.want) {
			t.Errorf("%s: %v %v, want %v", name, got, err, c.want)
		}
	}
	// A config that does not read is the release's error, never a release that needs nothing.
	root := project(t, "shop", map[string]string{"compose.yaml": "services: {}\n", remote.ConfigFile: "project: shop\ninstances: [a]\n"})
	if _, err := ProjectNeeds(filepath.Join(root, ProjectDirName), nil); err == nil {
		t.Error("a config that does not read: no error")
	}
}
