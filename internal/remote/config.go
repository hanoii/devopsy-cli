package remote

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/uids"

	"go.yaml.in/yaml/v3"
)

// ConfigFile is a project's devopsy config, inside .devopsy/. Committed.
const ConfigFile = "config.yaml"

// LocalConfigFile is read over ConfigFile, for one machine. Not committed,
// never released.
const LocalConfigFile = "config.local.yaml"

// UserConfigFile is the user-level config: $DEVOPSY_HOME/config.yaml, else
// $XDG_CONFIG_HOME/devopsy/config.yaml (~/.config/devopsy/config.yaml). Its
// aliases work from any directory, and on a server its releases: say where
// that machine keeps releases. Not ~/.devopsy: devopsy would take the home
// directory for a project.
func UserConfigFile() string {
	home, _ := os.UserHomeDir()
	return userConfigFile(os.Getenv, home)
}

// userConfigFile is UserConfigFile from getenv and the home directory ("" for none).
func userConfigFile(getenv func(string) string, home string) string {
	if h := getenv("DEVOPSY_HOME"); h != "" {
		return filepath.Join(h, ConfigFile)
	}
	if x := getenv("XDG_CONFIG_HOME"); x != "" {
		return filepath.Join(x, "devopsy", ConfigFile)
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".config", "devopsy", ConfigFile)
}

// DefaultKeep is how many releases stay on a server when nothing says.
const DefaultKeep = 5

// Modes of a target.
const (
	ModeImage = "image" // only .devopsy/ is released; images come from a registry
	ModeBuild = "build" // the whole project is released and built on the server
)

// Project is what a project's config says about the project itself.
type Project struct {
	// Name is the project's name on every server: its directory under the
	// release root, and the start of its compose project names.
	Name string
	// CommittedName is config.yaml's project: alone, never config.local.yaml's: what the
	// project's uid hashes without a target, so it matches every server's.
	CommittedName string
	// Instances is the project's instances: true, or a map of them, makes every target
	// name one, false refuses them.
	Instances bool
	// Keep is the project's releases.keep, 0 when it sets none.
	Keep int
	// Secrets are the names (and * patterns) of the variables whose
	// values devopsy masks.
	Secrets []string
	// Public are names that look like secrets and are not: the release's
	// and --vars set's check skips them.
	Public []string
	// Dir is the project's .devopsy/.
	Dir string
}

// instanceUnknown stands for the instance in the path of a target resolved leniently without
// the one its project needs (InstanceMissing).
const instanceUnknown = "<instance>"

// needsInstance is the refusal of env's address in project, which has instances, naming none.
func needsInstance(project, env string) error {
	return &report.Failure{Msg: project + " needs an instance", Remedies: []report.Remedy{report.Fix("name it in the address, before the environment and a slash " + report.Example("@eu/"+env)), report.Fix("set " + InstanceVar)}}
}

// InstanceMissing is the refusal of t, an environment resolved leniently with no instance in
// a project that needs one (its path holds instanceUnknown), nil for any other: what a flag
// that takes a server's address too refuses once it acts on an environment's.
func InstanceMissing(t *Target) error {
	project, rest, _ := strings.Cut(t.Path, "/")
	if t.Name == "" || !strings.HasPrefix(rest, instanceUnknown+"/") {
		return nil
	}
	return needsInstance(project, t.Name)
}

// Target is an environment of a project as configured (environments: in
// config.yaml), and, once resolved for a command, where it goes: server,
// instance and paths. For an alias, User is set and Source is the alias's.
type Target struct {
	// Name is the environment's name (an alias's own name in Targets()).
	Name string `yaml:"-"`
	// Host is the server: an SSH destination or ~/.ssh/config alias, from
	// the address, DEVOPSY_SERVER_<ENVIRONMENT> or DEVOPSY_SERVER. Never in
	// a project's config: where it runs is a deployment fact.
	Host string `yaml:"-"`
	// Path is the directory on the server, relative to its release root:
	// <project>[/<instance>]/<environment>.
	Path string `yaml:"-"`
	Mode string `yaml:"mode"`
	// Env is written into each release's devopsy-target.env, beside its
	// code/ (TargetEnvFile): per-environment, committed, non-secret
	// settings like PROXY_DOMAINS.
	Env map[string]string `yaml:"env"`
	// Release and Rollback are what --release and --rollback run: required
	// for them, see Steps.
	Release  *Steps `yaml:"release"`
	Rollback *Steps `yaml:"rollback"`
	// Destroy is what --destroy runs in the current release before devopsy
	// removes the directory: a devopsy command line, required for it. The
	// project takes its containers, volumes and data down; devopsy knows
	// none of them.
	Destroy string `yaml:"destroy"`
	// Reload is what --reload runs in the current release, once its
	// variables and imports are read again: a devopsy command line,
	// optional. Without one, devopsy's own up of what the release fetched
	// (ReloadDefault): never the run step, which a sync reruns because its
	// data moved, and which may do far more than apply variables.
	Reload string `yaml:"reload"`
	// Releases holds the environment's keep.
	Releases *TargetReleases `yaml:"releases"`
	// Snapshots is its snapshots: section, as written (merged over
	// defaults key by key); SnapshotsManual and SnapshotsRelease what its
	// kinds resolve to, and SnapshotsMirror whether its takes keep a
	// mirror (off unless set).
	Snapshots        *TargetSnapshots `yaml:"snapshots"`
	SnapshotsManual  SnapshotSetting  `yaml:"-"`
	SnapshotsRelease SnapshotSetting  `yaml:"-"`
	SnapshotsMirror  bool             `yaml:"-"`
	// Parent is the environment this one is a copy of (a concrete key of
	// environments:, never itself): its first release syncs the parent's
	// data, and --sync resyncs it. Empty: not a child. Only an
	// environment names one, never defaults:, so a child shows where it
	// is defined: it gets its parent's data, secrets included.
	Parent string `yaml:"parent"`
	// ParentTarget is Parent resolved for a command, one level only (its
	// own ParentTarget stays nil): the child's instance, the server from
	// the usual variables only, never the child's (strictly, none is an
	// error in ParentErr). nil without a parent; under DescribeTarget it
	// may have no server yet, and is nil when it cannot be resolved at
	// all.
	ParentTarget *Target `yaml:"-"`
	// ParentErr is why LoadTarget could not resolve Parent (ParentTarget
	// is nil then): an error only for what syncs, so every other command
	// works on a child whatever its parent's state.
	ParentErr error `yaml:"-"`
	// Inherit names the variables this environment's children get from it:
	// read from its server's .env files and written at the same level on
	// the child's side, on a child's first release and every --sync.
	Inherit []string `yaml:"inherit"`

	// Address is the resolved target, <server>:[<instance>/]<environment>.
	Address string `yaml:"-"`
	// Typed is the address as typed (without its @), for hints (TypedAddress), "" for a
	// target devopsy resolved itself (a parent).
	Typed string `yaml:"-"`
	// User and Source are set when the target came from an alias: it
	// releases only from Source.
	User   bool   `yaml:"-"`
	Source string `yaml:"-"`
	// Alias is the alias's name, if any.
	Alias string `yaml:"-"`
	// File is where the environment was defined.
	File string `yaml:"-"`
	// Pattern is the environments: key this one matched, when not its name.
	Pattern string `yaml:"-"`
	// Project is the target's project: nil only for an alias without source
	// or project.
	Project *Project `yaml:"-"`
	// Instance is the instance, if any.
	Instance string `yaml:"-"`
	// Levels are the directories above the target's path holding shared
	// .env files, relative to the release root: the project's and the
	// instance's.
	Levels []Level `yaml:"-"`
	// Keep is how many releases to keep: the environment's releases.keep,
	// else the project's, else 0 (the server's default).
	Keep int `yaml:"-"`
	// nulls are what it sets to null, removing a default: "env.KEY",
	// "inherit", "parent", "snapshots...".
	nulls map[string]bool
	// From says where each value came from, for --debug: "server",
	// "instance", "path", and each value a config sets (origins): "mode",
	// "release", "rollback", "destroy", "reload", "keep", "parent",
	// "inherit", "snapshots.<kind>.enabled", "snapshots.<kind>.keep" (manual,
	// release: KeepsOff reads them by a key it builds), "env.KEY". A file, "defaults in" or "releases: in" a file, a
	// variable or the address.
	From map[string]string `yaml:"-"`
}

// KeepOff is a snapshot kind whose keep the environment's own config sets while the kind is
// off there (release: {keep: 2} meaning "on, keep 2"): its name and that keep.
type KeepOff struct {
	Kind string
	Keep int
}

// KeepsOff are t's KeepOff, manual first: a keep from defaults: is a count for the
// environments that turn the kind on, never one, and an environment that turns it off itself
// (enabled: false beside its keep) means it.
func (t *Target) KeepsOff() []KeepOff {
	var off []KeepOff
	own := func(key string) bool {
		from := t.From["snapshots."+key]
		return from != "" && !strings.HasPrefix(from, defaultsFrom)
	}
	for _, k := range []struct {
		name string
		set  SnapshotSetting
	}{{"manual", t.SnapshotsManual}, {"release", t.SnapshotsRelease}} {
		if !k.set.Enabled && own(k.name+".keep") && !own(k.name+".enabled") {
			off = append(off, KeepOff{k.name, k.set.Keep})
		}
	}
	return off
}

// ReloadDefault is what --reload runs without a reload: step, as devopsy
// arguments: compose's up past project commands, recreating what changed
// with the release's images, never building or pulling one (a missing
// image fails it).
var ReloadDefault = []string{"--", "up", "-d", "--wait", "--no-build", "--pull", "never"}

// Alias is a shortcut for a target, in the user-level config: to: is an
// address, in the project at source: (which it releases from) or, without
// source, named project: (commands only).
type Alias struct {
	To      string `yaml:"to"`
	Source  string `yaml:"source"`
	Project string `yaml:"project"`
}

// Level is a directory shared by several targets on a server, holding a
// .env linked into their releases as Link.
type Level struct {
	Name string // "project" or "instance"
	Dir  string // relative to the release root
	Link string // the file name in a release's .devopsy/
}

// TargetReleases is a target's or a project's releases: section.
type TargetReleases struct {
	Keep int `yaml:"keep"`
}

// TargetSnapshots is an environment's snapshots: section: each kind of
// snapshot, {enabled, keep}, true and false shorthand for {enabled: ...}
// alone (decided 2026-10-25: defaults: can then give a keep without
// turning a kind on everywhere): manual and release ones, and the mirror.
type TargetSnapshots struct {
	Manual  *SnapshotKind `yaml:"manual"`
	Release *SnapshotKind `yaml:"release"`
	// Mirror is whether takes keep a mirror of the data (nil: no).
	Mirror *bool `yaml:"mirror"`
}

// SnapshotKind is one kind's settings as written: unset fields come from
// what is below it (defaults, then the built-in DefaultManualSnapshots).
type SnapshotKind struct {
	Enabled *bool
	// Keep is how many stay (0: what is below), KeepAll every one whose
	// release is kept (release snapshots only).
	Keep int
}

// KeepAll is a release snapshots' keep: all: every snapshot whose release
// is kept.
const KeepAll = -1

// UnmarshalYAML reads true, false or {enabled, keep}, keep a number or
// all.
func (k *SnapshotKind) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		var b bool
		if err := n.Decode(&b); err != nil {
			return errors.New("true, false, or {enabled: true|false, keep: <n>}")
		}
		k.Enabled = &b
		return nil
	}
	var m struct {
		Enabled *bool     `yaml:"enabled"`
		Keep    yaml.Node `yaml:"keep"`
	}
	if n.Kind != yaml.MappingNode {
		return errors.New("true, false, or {enabled: true|false, keep: <n>}")
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if key := n.Content[i].Value; key != "enabled" && key != "keep" {
			return fmt.Errorf("unknown key %q (enabled, keep)", key)
		}
	}
	if err := n.Decode(&m); err != nil {
		return errors.New("enabled: true or false, keep: a number")
	}
	k.Enabled = m.Enabled
	// keep: ~ is a null (nullKeys), back to what is below.
	if m.Keep.Kind != 0 && m.Keep.Tag != "!!null" {
		if m.Keep.Value == "all" {
			k.Keep = KeepAll
			return nil
		}
		var keep int
		if err := m.Keep.Decode(&keep); err != nil {
			return errors.New("keep: a number, or all (release snapshots)")
		}
		if keep < 1 {
			return errors.New("keep is at least 1")
		}
		k.Keep = keep
	}
	return nil
}

// SnapshotSetting is one kind resolved for an environment: Keep is
// KeepAll for every release snapshot whose release is kept.
type SnapshotSetting struct {
	Enabled bool
	Keep    int
}

// DefaultManualSnapshots is what an environment's manual snapshots are
// when nothing says: on, three kept.
var DefaultManualSnapshots = SnapshotSetting{Enabled: true, Keep: 3}

// DefaultReleaseSnapshots is what its release snapshots are when nothing
// says: off, one kept (the release before).
var DefaultReleaseSnapshots = SnapshotSetting{Enabled: false, Keep: 1}

// Steps are what --release or --rollback runs, in phases, so the upload,
// the switch of `current` and the release lock are always where devopsy
// puts them:
//
//   - Before: steps before anything changes, local (on this machine) then
//     remote (on the server, in the current release, under the lock). A
//     failure stops there.
//   - then --release uploads (complete, not live);
//   - Prepare: remote steps in the new release (for a rollback, the one
//     restored), before it goes live: generating secrets, say. Then
//     devopsy checks that every variable compose requires is set. A failure
//     leaves `current` alone.
//   - Run: one remote step, once the release is current: the release
//     itself. A failure switches `current` back and runs the previous
//     release's rollback run step (else its release run), so its
//     containers are the previous release's again.
//   - After: steps once it is live, remote then local. A failure is
//     reported; nothing is undone.
//
// The remote phases share one SSH session, which holds the lock: hence local
// before steps first and local after steps last. Each step is a devopsy
// command line, split on spaces (no quoting). A plain string is Run alone.
type Steps struct {
	Before  []Step
	Prepare StepList
	Run     string
	After   []Step
}

// Step is one devopsy command line, run on the operator's machine or on the
// server.
type Step struct {
	Remote bool
	Cmd    string
}

func (s Step) String() string {
	if s.Remote {
		return "remote: " + s.Cmd
	}
	return "local: " + s.Cmd
}

// UnmarshalYAML refuses unknown keys: a typo (prepares:) would otherwise
// release without running anything.
func (s *Steps) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		s.Run = n.Value
		return nil
	}
	if n.Kind != yaml.MappingNode {
		return fmt.Errorf("line %d: expected a command, or before, prepare, run and after", n.Line)
	}
	for i := 0; i < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		var err error
		switch k.Value {
		case "before":
			s.Before, err = decodePhase(v, "before")
		case "after":
			s.After, err = decodePhase(v, "after")
		case "prepare":
			err = v.Decode(&s.Prepare)
		case "run":
			err = v.Decode(&s.Run)
		default:
			return fmt.Errorf("line %d: unknown key %q (before, prepare, run, after)", k.Line, k.Value)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// decodePhase reads before's or after's list of {local: cmd} and {remote:
// cmd}, in the order the one SSH session allows.
func decodePhase(n *yaml.Node, phase string) ([]Step, error) {
	if n.Kind != yaml.SequenceNode {
		return nil, fmt.Errorf("line %d: %s is a list of {local: <command>} and {remote: <command>}", n.Line, phase)
	}
	var steps []Step
	for _, item := range n.Content {
		if item.Kind != yaml.MappingNode || len(item.Content) != 2 || (item.Content[0].Value != "local" && item.Content[0].Value != "remote") || item.Content[1].Kind != yaml.ScalarNode {
			return nil, fmt.Errorf("line %d: a %s step is {local: <command>} or {remote: <command>}", item.Line, phase)
		}
		step := Step{Remote: item.Content[0].Value == "remote", Cmd: item.Content[1].Value}
		if len(steps) > 0 {
			last := steps[len(steps)-1]
			if phase == "before" && last.Remote && !step.Remote {
				return nil, fmt.Errorf("line %d: local before steps go first: remote ones run in the release's SSH session, under its lock", item.Line)
			}
			if phase == "after" && !last.Remote && step.Remote {
				return nil, fmt.Errorf("line %d: remote after steps go first: they run in the release's SSH session, under its lock", item.Line)
			}
		}
		steps = append(steps, step)
	}
	return steps, nil
}

// Commands lists the command lines of steps run on the server (remote) or
// on the operator's machine.
func Commands(steps []Step, remote bool) []string {
	var out []string
	for _, s := range steps {
		if s.Remote == remote {
			out = append(out, s.Cmd)
		}
	}
	return out
}

// StepList is one command or a list of them.
type StepList []string

// UnmarshalYAML takes a single string as a list of one.
func (l *StepList) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		*l = StepList{n.Value}
		return nil
	}
	var list []string
	if err := n.Decode(&list); err != nil {
		return err
	}
	*l = list
	return nil
}

// StepArgs splits a step into devopsy's arguments.
func StepArgs(step string) []string {
	return strings.Fields(step)
}

var (
	envName = uids.EnvRe
	// aliasRe is an alias's name, which names no variable.
	aliasRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]*$`)
	// nameRe is a project's or an instance's name: a directory and part of
	// compose and host names.
	nameRe  = uids.NameRe
	varName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// Releases is the releases: section of the user-level config: settings of
// the machine releases land on.
type Releases struct {
	// Root is where releases live: relative paths resolve against it. Named: the config names
	// it, which ReleaseSettings fills in (the home's otherwise).
	Root  string `yaml:"root"`
	Named bool   `yaml:"-"`
	// Keep is the default for projects; MaxKeep caps any project's.
	Keep    int `yaml:"keep"`
	MaxKeep int `yaml:"max_keep"`
	// Snapshots is the machine's snapshots: section, Firewall its firewall: section, GC its
	// gc: section, Activity its activity: section (ReleaseSettings fills them in).
	Snapshots ServerSnapshots `yaml:"-"`
	Firewall  ServerFirewall  `yaml:"-"`
	GC        ServerGC        `yaml:"-"`
	Activity  ServerActivity  `yaml:"-"`
}

// ServerActivity is the user-level config's activity: section, on a server: the activity
// log's retention, MaxSize the bytes past which it is rotated (at its daily run) and MaxAge
// how long a rotated file is kept, in whole days, logrotate's unit; NoSyslog its copy to syslog
// off (syslog: false), its zero value the copy on, as a config that sets nothing has it.
type ServerActivity struct {
	MaxSize  int64
	MaxDays  int
	NoSyslog bool
}

// The activity log's retention when the config sets none: 10 MiB, and a year and a day.
const (
	DefaultActivityMaxSize = 10 << 20
	DefaultActivityMaxDays = 366
)

// wholeDays is d in days, rounded up, never past what a duration holds: d + 24h - 1 would
// overflow near its top.
func wholeDays(d time.Duration) int {
	days := d / (24 * time.Hour)
	if d%(24*time.Hour) != 0 {
		days++
	}
	return int(days)
}

// ParseSize reads a size: bytes, or a whole number with K, M or G (powers of 1024), more than
// none.
func ParseSize(s string) (int64, error) {
	n, mult := s, int64(1)
	for _, u := range []struct {
		suffix string
		mult   int64
	}{{"K", 1 << 10}, {"M", 1 << 20}, {"G", 1 << 30}} {
		if v, ok := strings.CutSuffix(s, u.suffix); ok {
			n, mult = v, u.mult
			break
		}
	}
	v, err := strconv.ParseInt(n, 10, 64)
	if err != nil || v <= 0 || v > math.MaxInt64/mult {
		return 0, fmt.Errorf("bytes, or a number with K, M or G (500K, 10M), not %q", s)
	}
	return v * mult, nil
}

// ServerGC is the user-level config's gc: section, on a server: the ages of what --gc
// removes. Containers is how long an exited one-off container stays, BuildCache how long
// build cache unused stays, on every builder.
type ServerGC struct {
	Containers time.Duration
	BuildCache time.Duration
}

// The gc: ages when the config sets none.
const (
	DefaultGCContainers = 24 * time.Hour
	DefaultGCBuildCache = 30 * 24 * time.Hour
)

// ParseAge reads an age: a Go duration (36h, 90m) or a whole number of days (7d), more than
// none.
func ParseAge(s string) (time.Duration, error) {
	var d time.Duration
	var err error
	if n, ok := strings.CutSuffix(s, "d"); ok {
		var days int
		days, err = strconv.Atoi(n)
		d = time.Duration(days) * 24 * time.Hour
		if err == nil && (days <= 0 || days > math.MaxInt64/int(24*time.Hour)) {
			err = errors.New("out of range")
		}
	} else {
		d, err = time.ParseDuration(s)
	}
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("a duration (6h, 90m) or days (7d), not %q", s)
	}
	return d, nil
}

// ServerFirewall is the user-level config's firewall: section, on a server: Metadata,
// whether containers' packets to the cloud's metadata services are dropped
// (MetadataBlock, the default) or let through (MetadataAllow).
type ServerFirewall struct {
	Metadata string `yaml:"metadata"`
}

// A server's firewall: metadata: values.
const (
	MetadataBlock = "block"
	MetadataAllow = "allow"
)

// ServerSnapshots is the user-level config's snapshots: section, on a
// server: where snapshots go, Root ("" for each environment's
// snapshots/), MaxKeep, the cap on any environment's manual keep, and
// Mirror, false when no environment there may keep a mirror (nil: each
// environment decides).
type ServerSnapshots struct {
	Root    string `yaml:"root"`
	MaxKeep int    `yaml:"max_keep"`
	Mirror  *bool  `yaml:"mirror"`
}

// MirrorsOff says the server keeps no environment's mirror.
func (s ServerSnapshots) MirrorsOff() bool { return s.Mirror != nil && !*s.Mirror }

// configFile is one config file as read.
type configFile struct {
	project   string
	instances *bool
	// entries are instances:' entries when it is a map (instancesMap), by instance name.
	entries      map[string]*Target
	instancesMap bool
	keep         int
	secrets      []string
	public       []string
	releases     *Releases
	snapshots    *ServerSnapshots
	firewall     *ServerFirewall
	gc           *ServerGC
	activity     *ServerActivity
	door         *Door
	// doorErr is door:'s error, a DoorUnread: the door's alone (ServerDoor), every other
	// reader of the config going on without it.
	doorErr       error
	defaults      *Target
	defaultsNulls map[string]bool
	environments  map[string]*Target
	aliases       map[string]Alias
	borders       bool
}

// readConfigFile reads a project's (user false) or the user-level (user
// true) config. Unknown keys are errors: a typo would otherwise be ignored.
func readConfigFile(file string, user bool) (*configFile, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	return parseConfigFile(file, data, user)
}

// parseConfigFile is readConfigFile of data, file's text, read written out (configNodes).
func parseConfigFile(file string, data []byte, user bool) (*configFile, error) {
	top, err := configNodes(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	f := &configFile{environments: map[string]*Target{}, aliases: map[string]Alias{}}
	for key, node := range top {
		switch {
		case key == "project" && !user:
			if err := node.Decode(&f.project); err != nil || !nameRe.MatchString(f.project) {
				return nil, fmt.Errorf("%s: project: lowercase letters, digits and -", file)
			}
		case key == "instances" && !user:
			on, entries, err := decodeInstances(file, &node)
			if err != nil {
				return nil, err
			}
			f.instances, f.entries, f.instancesMap = &on, entries, entries != nil
		case key == "secrets" && !user:
			secrets, err := decodeSecrets(&node)
			if err != nil {
				return nil, fmt.Errorf("%s: secrets: %w", file, err)
			}
			f.secrets = secrets
		case key == "public" && !user:
			public, err := decodeSecrets(&node)
			if err != nil {
				return nil, fmt.Errorf("%s: public: %w", file, err)
			}
			f.public = public
		case key == "releases":
			var r Releases
			if err := node.Decode(&r); err != nil {
				return nil, fmt.Errorf("%s: releases: %w", file, err)
			}
			for i := 0; i+1 < len(node.Content); i += 2 {
				switch k := node.Content[i].Value; {
				case k == "keep":
				case (k == "root" || k == "max_keep") && user:
				case k == "root" || k == "max_keep":
					return nil, fmt.Errorf("%s: releases: %s belongs to each machine's user-level config (~/.config/devopsy/config.yaml there), never to a project", file, k)
				default:
					return nil, fmt.Errorf("%s: releases: unknown key %q", file, k)
				}
			}
			if r.Keep < 0 || r.MaxKeep < 0 {
				return nil, fmt.Errorf("%s: releases: keep and max_keep are at least 1", file)
			}
			f.releases, f.keep = &r, r.Keep
		case key == "door" && user:
			d, err := decodeDoor(node)
			if err != nil {
				f.doorErr = fmt.Errorf("%s: door: %w", file, &DoorUnread{Err: err})
				continue
			}
			f.door = d
		case key == "firewall" && !user:
			return nil, fmt.Errorf("%s: firewall: belongs to each server's user-level config (~/.config/devopsy/config.yaml there), never to a project", file)
		case key == "firewall":
			var fw ServerFirewall
			for i := 0; i+1 < len(node.Content); i += 2 {
				if k := node.Content[i].Value; k != "metadata" {
					return nil, fmt.Errorf("%s: firewall: unknown key %q (metadata)", file, k)
				}
			}
			if err := node.Decode(&fw); err != nil {
				return nil, fmt.Errorf("%s: firewall: %w", file, err)
			}
			if fw.Metadata != MetadataBlock && fw.Metadata != MetadataAllow && fw.Metadata != "" {
				return nil, fmt.Errorf("%s: firewall: metadata: %s or %s, not %q", file, MetadataBlock, MetadataAllow, fw.Metadata)
			}
			f.firewall = &fw
		case key == "gc" && !user:
			return nil, fmt.Errorf("%s: gc: belongs to each server's user-level config (~/.config/devopsy/config.yaml there), never to a project", file)
		case key == "gc":
			gc := ServerGC{}
			for i := 0; i+1 < len(node.Content); i += 2 {
				k, v := node.Content[i].Value, node.Content[i+1]
				var to *time.Duration
				switch k {
				case "containers":
					to = &gc.Containers
				case "build_cache":
					to = &gc.BuildCache
				default:
					return nil, fmt.Errorf("%s: gc: unknown key %q (containers, build_cache)", file, k)
				}
				if v.Kind != yaml.ScalarNode {
					return nil, fmt.Errorf("%s: gc: %s: a duration (6h, 90m) or days (7d)", file, k)
				}
				d, err := ParseAge(v.Value)
				if err != nil {
					return nil, fmt.Errorf("%s: gc: %s: %w", file, k, err)
				}
				*to = d
			}
			f.gc = &gc
		case key == "activity" && !user:
			return nil, fmt.Errorf("%s: activity: belongs to each server's user-level config (~/.config/devopsy/config.yaml there), never to a project", file)
		case key == "activity":
			var a ServerActivity
			for i := 0; i+1 < len(node.Content); i += 2 {
				k, v := node.Content[i].Value, node.Content[i+1]
				if v.Kind != yaml.ScalarNode {
					return nil, fmt.Errorf("%s: activity: %s: one value", file, k)
				}
				switch k {
				case "max_size":
					n, err := ParseSize(v.Value)
					if err != nil {
						return nil, fmt.Errorf("%s: activity: max_size: %w", file, err)
					}
					a.MaxSize = n
				case "max_age":
					d, err := ParseAge(v.Value)
					if err != nil {
						return nil, fmt.Errorf("%s: activity: max_age: %w", file, err)
					}
					// Whole days, logrotate's unit, rounded up: a log kept at least as long.
					a.MaxDays = wholeDays(d)
				case "syslog":
					// A null (no value, ~) decodes to false without an error: refused as the
					// copy's off would be taken without a word.
					var on bool
					if v.Tag == "!!null" || v.Decode(&on) != nil {
						return nil, fmt.Errorf("%s: activity: syslog: true or false, not %q", file, v.Value)
					}
					a.NoSyslog = !on
				default:
					return nil, fmt.Errorf("%s: activity: unknown key %q (max_size, max_age, syslog)", file, k)
				}
			}
			f.activity = &a
		case key == "snapshots" && !user:
			return nil, fmt.Errorf("%s: snapshots: goes under defaults: or an environment (snapshots: {manual: ...}); root and max_keep belong to each machine's user-level config", file)
		case key == "snapshots":
			var sn ServerSnapshots
			for i := 0; i+1 < len(node.Content); i += 2 {
				if k := node.Content[i].Value; k != "root" && k != "max_keep" && k != "mirror" {
					return nil, fmt.Errorf("%s: snapshots: unknown key %q (root, max_keep, mirror)", file, k)
				}
			}
			if err := node.Decode(&sn); err != nil {
				return nil, fmt.Errorf("%s: snapshots: %w", file, err)
			}
			if sn.MaxKeep < 0 {
				return nil, fmt.Errorf("%s: snapshots: max_keep is at least 1", file)
			}
			f.snapshots = &sn
		case key == "defaults" && !user:
			t, nulls, err := decodeTarget(file, "defaults", &node, defaultsKeys)
			if err != nil {
				return nil, err
			}
			if t != nil {
				t.From = origins(t, defaultsFrom+file)
			}
			f.defaults, f.defaultsNulls = t, nulls
		case key == "environments" && !user:
			nodes, err := namedNodes(file, "environments", &node, "an environment", " or a pattern", envName.MatchString)
			if err != nil {
				return nil, err
			}
			for name, n := range nodes {
				if !envName.MatchString(name) && !isPattern(name) {
					return nil, fmt.Errorf("%s: environments: %q: lowercase letters, digits and - between them, * in patterns", file, name)
				}
				t, nulls, err := decodeTarget(file, name, &n, environmentKeys)
				if err != nil {
					return nil, err
				}
				if t == nil {
					t = &Target{}
				}
				t.From = origins(t, file)
				t.nulls = nulls
				t.File = file
				f.environments[name] = t
			}
		case key == "borders" && user:
			if err := node.Decode(&f.borders); err != nil {
				return nil, fmt.Errorf("%s: borders: true or false", file)
			}
		case key == "aliases" && user:
			if err := node.Decode(&f.aliases); err != nil {
				return nil, fmt.Errorf("%s: aliases: %w", file, err)
			}
			for i := 0; i+1 < len(node.Content); i += 2 {
				name := node.Content[i].Value
				if !aliasRe.MatchString(name) {
					return nil, fmt.Errorf("%s: aliases: %q: lowercase letters, digits, '.', '_' and '-'", file, name)
				}
				for j := 0; j+1 < len(node.Content[i+1].Content); j += 2 {
					switch k := node.Content[i+1].Content[j].Value; k {
					case "to", "source", "project":
					default:
						return nil, fmt.Errorf("%s: aliases: %s: unknown key %q (to, source, project)", file, name, k)
					}
				}
				if a := f.aliases[name]; a.To == "" {
					return nil, fmt.Errorf("%s: aliases: %s: to: is required, an address like vm1:main", file, name)
				}
			}
		default:
			return nil, fmt.Errorf("%s: unknown key %q", file, key)
		}
	}
	return f, nil
}

// secretPattern is a secrets: entry: a variable name, * standing for any
// characters.
var secretPattern = regexp.MustCompile(`^[A-Za-z_*][A-Za-z0-9_*]*$`)

// decodeSecrets reads a secrets: or public: list.
func decodeSecrets(n *yaml.Node) ([]string, error) {
	if n.Kind != yaml.SequenceNode {
		return nil, errors.New("a list of variable names, * for any characters")
	}
	secrets := []string{}
	for _, v := range n.Content {
		if v.Kind != yaml.ScalarNode || !secretPattern.MatchString(v.Value) {
			return nil, fmt.Errorf("%q is not a variable name (* for any characters)", v.Value)
		}
		secrets = append(secrets, v.Value)
	}
	return secrets, nil
}

// ConfigSecrets reads only secrets: from a config's content, leniently: a
// server's config may come from another devopsy version. ok is false when
// it cannot tell.
func ConfigSecrets(data []byte) (secrets []string, ok bool) {
	top, err := configNodes(data)
	if err != nil {
		return nil, false
	}
	n, found := top["secrets"]
	if !found {
		return nil, true
	}
	secrets, err = decodeSecrets(&n)
	return secrets, err == nil
}

// configNodes are the sections of a config's text by their keys, each a node of the text
// written out (ReadYAML): every check below reads a node's kind, tag, value and keys as they
// are, none being an alias or holding a merge.
func configNodes(data []byte) (map[string]yaml.Node, error) {
	var top map[string]yaml.Node
	return top, DecodeYAML(data, &top)
}

// The keys a target's node takes (decodeTarget), by what it is: defaults: takes every key but
// parent (a parent is written where its child is), an environment all of them, and an
// instance's entry env alone.
var (
	defaultsKeys    = []string{"mode", "env", "release", "rollback", "destroy", "reload", "releases", "snapshots", "inherit"}
	environmentKeys = []string{"mode", "env", "release", "rollback", "destroy", "reload", "releases", "snapshots", "parent", "inherit"}
	instanceKeys    = []string{"env"}
)

// decodeInstances reads instances: true or false, or a map of instances by name, each entry
// its instance's settings (decodeTarget with instanceKeys). A map turns instances on as true
// does, true being an empty one, and never restricts names: an entry only gives its instance
// what it sets, entries nil for anything but a map. Null is false.
func decodeInstances(file string, n *yaml.Node) (on bool, entries map[string]*Target, err error) {
	if n.Kind != yaml.MappingNode {
		if err := n.Decode(&on); err != nil || n.Kind != yaml.ScalarNode {
			return false, nil, fmt.Errorf("%s: instances: true, false, or a map of instances %s", file, report.Example("site1: {env: {KEY: value}}"))
		}
		return on, nil, nil
	}
	nodes, err := namedNodes(file, "instances", n, "an instance", "", nameRe.MatchString)
	if err != nil {
		return false, nil, err
	}
	entries = map[string]*Target{}
	for name, node := range nodes {
		if !nameRe.MatchString(name) {
			return false, nil, fmt.Errorf("%s: instances: %q: lowercase letters, digits and - between them, never a pattern", file, name)
		}
		t, nulls, err := decodeTarget(file, "instances: "+name, &node, instanceKeys)
		if err != nil {
			return false, nil, err
		}
		if t == nil {
			t = &Target{}
		}
		t.From = origins(t, instanceFrom(name)+file)
		t.nulls = nulls
		t.File = file
		entries[name] = t
	}
	return true, entries, nil
}

// namedNodes are the entries of n, the mapping under key (environments, instances), by their
// names, none of them null (nullKeyError).
func namedNodes(file, key string, n *yaml.Node, one, orElse string, named func(string) bool) (map[string]yaml.Node, error) {
	if err := nullKeyError(file+": "+key, n, one, orElse, named); err != nil {
		return nil, err
	}
	var nodes map[string]yaml.Node
	if err := n.Decode(&nodes); err != nil {
		return nil, fmt.Errorf("%s: %s: %w", file, key, err)
	}
	return nodes, nil
}

// nullKeyError refuses the first null key (~, null, a key left out) of n, a mapping of names
// at where (its file and the keys above it), written in place, by alias or brought by a
// merge: a decode into names drops it and what it holds without a word. It is said as the
// text writes it, one left out as a value with no key. Each key is the name of what one says
// (an instance), or what orElse says (a pattern), and a word YAML reads as null that one
// could be named (named) is told how to be that name, in quotes.
func nullKeyError(where string, n *yaml.Node, one, orElse string, named func(string) bool) error {
	k := nullKey(n)
	if k == nil {
		return nil
	}
	what, quoted := "a null key ("+k.Value+")", ""
	if k.Value == "" {
		what = "a value with no key"
	}
	if k.Value != "" && k.Value != "~" && named(k.Value) {
		quoted = fmt.Sprintf("; for %s named %s, write %q in quotes", one, k.Value, k.Value)
	}
	return fmt.Errorf("%s: %s: each key is %s's name%s%s", where, what, one, orElse, quoted)
}

// nullKey is the first null key of the mapping n, nil without one.
func nullKey(n *yaml.Node) *yaml.Node {
	if n.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if k := n.Content[i]; k.Tag == "!!null" {
			return k
		}
	}
	return nil
}

// decodeTarget reads a target's node, defaults:, an environment or an instance's entry, which
// takes keys alone, env's each a variable's name, none of them null.
func decodeTarget(file, name string, n *yaml.Node, keys []string) (*Target, map[string]bool, error) {
	if n.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(n.Content); i += 2 {
			switch k, v := n.Content[i].Value, n.Content[i+1]; {
			case !slices.Contains(keys, k):
				return nil, nil, fmt.Errorf("%s: %s: unknown key %q (%s)", file, name, k, strings.Join(keys, ", "))
			case k == "env":
				if err := nullKeyError(file+": "+name+": env", v, "a variable", "", func(string) bool { return true }); err != nil {
					return nil, nil, err
				}
			case k == "snapshots":
				if err := checkSnapshots(v); err != nil {
					return nil, nil, fmt.Errorf("%s: %s: snapshots: %w", file, name, err)
				}
			case k == "parent":
				if v.Tag != "!!null" && (v.Kind != yaml.ScalarNode || !envName.MatchString(v.Value)) {
					return nil, nil, fmt.Errorf("%s: %s: parent: the name of another environment (not a pattern)", file, name)
				}
			case k == "inherit":
				if err := checkInherit(v); err != nil {
					return nil, nil, fmt.Errorf("%s: %s: inherit: %w", file, name, err)
				}
			}
		}
	}
	var t *Target
	if err := n.Decode(&t); err != nil {
		return nil, nil, fmt.Errorf("%s: %s: %w", file, name, err)
	}
	nulls := nullKeys(n)
	if t != nil {
		for k := range nulls {
			if env, ok := strings.CutPrefix(k, "env."); ok {
				delete(t.Env, env)
			}
		}
		if t.Releases != nil && t.Releases.Keep < 0 {
			return nil, nil, fmt.Errorf("%s: %s: releases: keep is at least 1", file, name)
		}
	}
	return t, nulls, nil
}

// checkSnapshots checks an environment's snapshots: keys: the kinds there
// are; root and max_keep are each machine's own.
func checkSnapshots(n *yaml.Node) error {
	if n.Kind != yaml.MappingNode {
		if n.Tag == "!!null" {
			return nil
		}
		return errors.New("a mapping: manual, release, mirror")
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		switch k := n.Content[i].Value; k {
		case "manual":
			if v := n.Content[i+1]; v.Kind == yaml.MappingNode {
				for j := 0; j+1 < len(v.Content); j += 2 {
					if v.Content[j].Value == "keep" && v.Content[j+1].Value == "all" {
						return errors.New("manual: keep: all is for release snapshots only: a number")
					}
				}
			}
		case "release", "mirror":
		case "root", "max_keep":
			return fmt.Errorf("%s belongs to each machine's user-level config (~/.config/devopsy/config.yaml there), never to a project", k)
		default:
			return fmt.Errorf("unknown key %q (manual, release, mirror)", k)
		}
	}
	return nil
}

// defaultsFrom and instanceFrom start the origin (From) of a value defaults: or an instance's
// entry sets, the file after them; an environment's own is its file alone.
const defaultsFrom = "defaults in "

func instanceFrom(name string) string { return "instances: " + name + " in " }

// EnvOrigin is where t's config sets its env's k: the config key it is under (defaults, its
// instance's instances: <name>, or its own environments: <key>, the key as written, a
// pattern's too) and the file, both "" for a key no config sets.
func (t *Target) EnvOrigin(k string) (key, file string) {
	from := t.From["env."+k]
	if from == "" {
		return "", ""
	}
	if file, ok := strings.CutPrefix(from, defaultsFrom); ok {
		return "defaults", file
	}
	if file, ok := strings.CutPrefix(from, instanceFrom(t.Instance)); ok && t.Instance != "" {
		return "instances: " + t.Instance, file
	}
	return "environments: " + cmp.Or(t.Pattern, t.Name), from
}

// OriginWords are the words of where a config sets a value, the config key it is under in
// file: the one wording of an origin, a release's file's (file by its base name, the
// operator's paths staying off the server) and --debug environments'.
func OriginWords(key, file string) string { return key + " in " + file }

// origins marks every value t sets as coming from from.
func origins(t *Target, from string) map[string]string {
	o := map[string]string{}
	set := func(field string, ok bool) {
		if ok {
			o[field] = from
		}
	}
	set("mode", t.Mode != "")
	set("release", t.Release != nil)
	set("rollback", t.Rollback != nil)
	set("destroy", t.Destroy != "")
	set("reload", t.Reload != "")
	set("keep", t.Releases != nil && t.Releases.Keep > 0)
	set("snapshots.manual.enabled", t.Snapshots != nil && t.Snapshots.Manual != nil && t.Snapshots.Manual.Enabled != nil)
	set("snapshots.manual.keep", t.Snapshots != nil && t.Snapshots.Manual != nil && t.Snapshots.Manual.Keep > 0)
	set("snapshots.release.enabled", t.Snapshots != nil && t.Snapshots.Release != nil && t.Snapshots.Release.Enabled != nil)
	set("snapshots.release.keep", t.Snapshots != nil && t.Snapshots.Release != nil && t.Snapshots.Release.Keep != 0)
	set("parent", t.Parent != "")
	set("inherit", t.Inherit != nil)
	for k := range t.Env {
		o["env."+k] = from
	}
	return o
}

// nullKeys lists what a target node sets to null, removing a default:
// "env.KEY" for env's KEY: ~, "inherit", "parent", and in snapshots:
// "snapshots", "snapshots.<kind>" and "snapshots.<kind>.<key>" (back to
// the built-in).
func nullKeys(n *yaml.Node) map[string]bool {
	nulls := map[string]bool{}
	if n.Kind != yaml.MappingNode {
		return nulls
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		switch k, v := n.Content[i].Value, n.Content[i+1]; {
		case (k == "inherit" || k == "snapshots" || k == "parent") && v.Tag == "!!null":
			nulls[k] = true
		case k == "snapshots" && v.Kind == yaml.MappingNode:
			for j := 0; j+1 < len(v.Content); j += 2 {
				kind, kv := v.Content[j].Value, v.Content[j+1]
				if kv.Tag == "!!null" {
					nulls["snapshots."+kind] = true
				}
				for l := 0; kv.Kind == yaml.MappingNode && l+1 < len(kv.Content); l += 2 {
					if kv.Content[l+1].Tag == "!!null" {
						nulls["snapshots."+kind+"."+kv.Content[l].Value] = true
					}
				}
			}
		case k == "env" && v.Kind == yaml.MappingNode:
			for j := 0; j+1 < len(v.Content); j += 2 {
				if v.Content[j+1].Tag == "!!null" {
					nulls["env."+v.Content[j].Value] = true
				}
			}
		}
	}
	return nulls
}

// checkInherit checks an inherit: list: variable names, each once, none that a tool reads from
// its own environment (ToolVar), devopsy's own among them (DEVOPSY_*, COMPOSE_PROJECT_NAME).
func checkInherit(n *yaml.Node) error {
	if n.Tag == "!!null" {
		return nil
	}
	if n.Kind != yaml.SequenceNode {
		return errors.New("a list of variable names")
	}
	seen := map[string]bool{}
	for _, v := range n.Content {
		k := v.Value
		switch {
		case v.Kind != yaml.ScalarNode || !VarNameRe.MatchString(k):
			return fmt.Errorf("%q is not a variable name", k)
		case ToolVar(k):
			return fmt.Errorf("%s is a name a tool on the host reads itself, never taken from another server: not inherited", k)
		case seen[k]:
			return fmt.Errorf("%s is listed twice", k)
		}
		seen[k] = true
	}
	return nil
}

// mergeDefaults returns over's fields on top of base's: for two defaults,
// defaults under an instance's entry or an environment, an entry's result
// under an environment (Config.layered), or a local environment or entry
// over the project's (mergeEnvironment). env merges key by key; nulls are
// over's keys that remove base's.
func mergeDefaults(base, over *Target, nulls map[string]bool) *Target {
	if base == nil {
		return over
	}
	t := *over
	from := map[string]string{}
	for k, v := range base.From {
		from[k] = v
	}
	for k := range nulls {
		delete(from, k)
	}
	for k, v := range over.From {
		from[k] = v
	}
	t.From = from
	if t.Mode == "" {
		t.Mode = base.Mode
	}
	if t.Release == nil {
		t.Release = base.Release
	}
	if t.Rollback == nil {
		t.Rollback = base.Rollback
	}
	if t.Destroy == "" {
		t.Destroy = base.Destroy
	}
	if t.Reload == "" {
		t.Reload = base.Reload
	}
	if t.Releases == nil {
		t.Releases = base.Releases
	}
	t.Snapshots = mergeSnapshots(base.Snapshots, over.Snapshots, nulls)
	if t.Inherit == nil && !nulls["inherit"] {
		t.Inherit = base.Inherit
	}
	if t.Parent == "" && !nulls["parent"] {
		t.Parent = base.Parent
	}
	env := map[string]string{}
	for k, v := range base.Env {
		env[k] = v
	}
	for k := range nulls {
		if e, ok := strings.CutPrefix(k, "env."); ok {
			delete(env, e)
		}
	}
	for k, v := range over.Env {
		env[k] = v
	}
	if len(env) > 0 {
		t.Env = env
	}
	return &t
}

// mergeEnvironment is the local file's environment, or its instance's
// entry, over the project's
// one of the same name, as defaults: merge (mergeDefaults), a parent
// too, parent: ~ removing it: each value says where it came from. What
// either removes stays removed below, from defaults:; the file is where
// it was first defined.
func mergeEnvironment(base, over *Target) *Target {
	t := mergeDefaults(base, over, over.nulls)
	t.nulls = map[string]bool{}
	for k := range base.nulls {
		t.nulls[k] = true
	}
	for k := range over.nulls {
		t.nulls[k] = true
	}
	t.File = base.File
	return t
}

// mergeSnapshots is over's snapshots: on base's, key by key; nulls
// remove what is below (snapshots, snapshots.<kind>,
// snapshots.<kind>.keep, snapshots.mirror).
func mergeSnapshots(base, over *TargetSnapshots, nulls map[string]bool) *TargetSnapshots {
	if nulls["snapshots"] {
		base = nil
	}
	if base == nil && over == nil {
		return nil
	}
	out := &TargetSnapshots{}
	if base != nil && !nulls["snapshots.mirror"] {
		out.Mirror = base.Mirror
	}
	if over != nil && over.Mirror != nil {
		out.Mirror = over.Mirror
	}
	kind := func(name string, of func(*TargetSnapshots) *SnapshotKind) *SnapshotKind {
		var b, o *SnapshotKind
		if base != nil && !nulls["snapshots."+name] {
			b = of(base)
		}
		if over != nil {
			o = of(over)
		}
		if b == nil && o == nil {
			return nil
		}
		m := SnapshotKind{}
		if b != nil {
			m = *b
		}
		if nulls["snapshots."+name+".enabled"] {
			m.Enabled = nil
		}
		if nulls["snapshots."+name+".keep"] {
			m.Keep = 0
		}
		if o != nil {
			if o.Enabled != nil {
				m.Enabled = o.Enabled
			}
			if o.Keep != 0 {
				m.Keep = o.Keep
			}
		}
		return &m
	}
	out.Manual = kind("manual", func(t *TargetSnapshots) *SnapshotKind { return t.Manual })
	out.Release = kind("release", func(t *TargetSnapshots) *SnapshotKind { return t.Release })
	return out
}

// resolveSnapshots is what one kind of an environment's snapshots:
// comes to, on s, its built-in default.
func resolveSnapshots(k *SnapshotKind, s SnapshotSetting) SnapshotSetting {
	if k != nil {
		if k.Enabled != nil {
			s.Enabled = *k.Enabled
		}
		if k.Keep != 0 {
			s.Keep = k.Keep
		}
	}
	return s
}

// Config is what a project's config files and the user-level one define.
type Config struct {
	// Project is nil outside a project or without config.yaml.
	Project *Project
	// Environments by key, names and patterns, defaults applied (layered).
	Environments map[string]*Target
	// defined are the environments by key as the files define them, the local file's over
	// the project's, before defaults: what a target resolves from (resolveTarget). nil for
	// an alias without source, which has no config.
	defined map[string]*Target
	// Defaults is defaults:, merged over the files; nil without one. A
	// local --release runs its release steps.
	Defaults *Target
	// Entries are instances:' entries by instance name, the local file's over the
	// project's: what each gives its instance (env), between defaults: and an environment's
	// own (layered). No list of the instances there are: one with no entry takes nothing.
	Entries map[string]*Target
	// Aliases are the user-level config's.
	Aliases map[string]Alias
	// Borders is the user-level config's borders:, the reports and lists
	// in boxes at a terminal.
	Borders bool
	// Files are the files read.
	Files []string
}

// LoadConfig reads the user-level config (aliases), then the project's
// config.yaml and config.local.yaml (projectDir is its .devopsy/, "" outside
// one).
func LoadConfig(projectDir string) (*Config, error) {
	return loadConfig(projectDir, ConfigFile, LocalConfigFile)
}

// loadConfig is LoadConfig reading the project's files named, in order.
func loadConfig(projectDir string, names ...string) (*Config, error) {
	c := &Config{Environments: map[string]*Target{}, defined: map[string]*Target{}, Entries: map[string]*Target{}, Aliases: map[string]Alias{}}
	if file := UserConfigFile(); file != "" {
		f, err := readConfigFile(file, true)
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		if f != nil {
			c.Files = append(c.Files, file)
			c.Aliases, c.Borders = f.aliases, f.borders
		}
	}
	if projectDir == "" {
		return c, nil
	}
	var defaults *Target
	for _, name := range names {
		file := filepath.Join(projectDir, name)
		f, err := readConfigFile(file, false)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		c.Files = append(c.Files, file)
		if c.Project == nil {
			c.Project = &Project{Dir: projectDir}
		}
		if f.project != "" {
			c.Project.Name = f.project
		}
		if f.instances != nil {
			c.Project.Instances = *f.instances
		}
		if f.keep > 0 {
			c.Project.Keep = f.keep
		}
		if f.secrets != nil {
			c.Project.Secrets = f.secrets
		}
		if f.public != nil {
			c.Project.Public = f.public
		}
		if f.defaults != nil {
			defaults = mergeDefaults(defaults, f.defaults, f.defaultsNulls)
		}
		for n, t := range f.environments {
			if prev := c.defined[n]; prev != nil {
				t = mergeEnvironment(prev, t)
			}
			c.defined[n] = t
		}
		for n, t := range f.entries {
			if prev := c.Entries[n]; prev != nil {
				t = mergeEnvironment(prev, t)
			}
			c.Entries[n] = t
		}
	}
	c.Defaults = defaults
	for n, t := range c.defined {
		c.Environments[n] = c.layered(t, "")
	}
	if err := validateParents(c.Environments); err != nil {
		return nil, err
	}
	return c, nil
}

// layered is what t, an environment as the files define it (defined), comes to in c at
// instance ("" for none, or one not known): its own keys over the instance's entry, if any,
// over the config's defaults:, outermost first as the address's scopes are (the project, the
// instance, the environment). The one layering, loadConfig's for Environments, with no
// instance, and a target's (resolveTarget).
func (c *Config) layered(t *Target, instance string) *Target {
	base := c.Defaults
	if entry := c.Entries[instance]; entry != nil {
		base = mergeDefaults(base, entry, entry.nulls)
	}
	if base == nil {
		return t
	}
	return mergeDefaults(base, t, t.nulls)
}

// validateParents checks each environment's parent: a concrete environment
// of the project, and no cycle, one naming itself included. Two
// environments that are each other's parent could never be released: a
// child's first release syncs from a released parent.
func validateParents(envs map[string]*Target) error {
	var names []string
	for n := range envs {
		if !strings.Contains(n, "*") {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	for n, t := range envs {
		if p := t.Parent; p != "" {
			if _, ok := envs[p]; !ok || strings.Contains(p, "*") {
				return fmt.Errorf("%s: environments: %s: parent %s is not an environment of the project (environments: %s)", t.File, n, p, strings.Join(names, ", "))
			}
		}
	}
	for _, n := range names {
		chain := []string{n}
		for p := envs[n].Parent; p != ""; p = envs[p].Parent {
			chain = append(chain, p)
			if p == n {
				return fmt.Errorf("%s: environments: parents form a cycle: %s", envs[n].File, strings.Join(chain, " > "))
			}
			if len(chain) > len(names) {
				break // a cycle elsewhere, reported from its own environment
			}
		}
	}
	return nil
}

// ValidName reports whether s can be a project's or an instance's name.
func ValidName(s string) bool { return nameRe.MatchString(s) }

// ValidEnvName reports whether s can be an environment's name.
func ValidEnvName(s string) bool { return envName.MatchString(s) }

// LoadProject reads only what a project's config says about the project.
func LoadProject(projectDir string) (*Project, error) {
	var p *Project
	for _, name := range []string{ConfigFile, LocalConfigFile} {
		f, err := readConfigFile(filepath.Join(projectDir, name), false)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if p == nil {
			p = &Project{Dir: projectDir}
		}
		if f.project != "" {
			p.Name = f.project
		}
		if f.project != "" && name == ConfigFile {
			p.CommittedName = f.project
		}
		if f.instances != nil {
			p.Instances = *f.instances
		}
		if f.keep > 0 {
			p.Keep = f.keep
		}
		if f.secrets != nil {
			p.Secrets = f.secrets
		}
		if f.public != nil {
			p.Public = f.public
		}
	}
	return p, nil
}

// ReleaseRootError is why root cannot be releases: root, nil when it can: a path not
// absolute, or /, which every command refuses.
func ReleaseRootError(root string) error {
	if !filepath.IsAbs(root) {
		return fmt.Errorf("releases: root must be an absolute directory: %s", root)
	}
	if filepath.Clean(root) == "/" {
		return errors.New("releases: root must not be /: releases would sit among the system's own directories")
	}
	return nil
}

// homeRoot is a releases: or snapshots: root as written, a leading ~ the user's home, home.
func homeRoot(root, home string) string {
	if strings.HasPrefix(root, "~/") || root == "~" {
		return filepath.Join(home, strings.TrimPrefix(root, "~"))
	}
	return root
}

// ReleaseRootIn is the release root another user's config at file names (releases: root, its
// ~ home), else that user's home: what the server's devopsy reads of a user other than itself
// (cmd/devopsy's otherDeployUser). A file that cannot be read or parsed names none.
func ReleaseRootIn(file, home string) string {
	if f, err := readConfigFile(file, true); err == nil && f != nil && f.releases != nil && f.releases.Root != "" {
		return homeRoot(f.releases.Root, home)
	}
	return home
}

// SnapshotsRootIn is the snapshots: root another user's user-level config sets, data its text
// read from file, its ~ that user's home, home; "" for none. A config that does not parse, or a
// root that is not absolute, is an error.
func SnapshotsRootIn(file string, data []byte, home string) (string, error) {
	f, err := parseConfigFile(file, data, true)
	if err != nil {
		return "", err
	}
	if f.snapshots == nil || f.snapshots.Root == "" {
		return "", nil
	}
	root := homeRoot(f.snapshots.Root, home)
	if !filepath.IsAbs(root) {
		return "", fmt.Errorf("%s: snapshots: root must be an absolute directory: %s", file, f.snapshots.Root)
	}
	return filepath.Clean(root), nil
}

// UserConfigFileOf is the user-level config of a user whose home is home, as its devopsy finds
// it with neither DEVOPSY_HOME nor XDG_CONFIG_HOME set.
func UserConfigFileOf(home string) string {
	return userConfigFile(func(string) string { return "" }, home)
}

// ReleaseSettings are the user-level config's releases: with defaults: the
// root (the home directory), keep and max_keep (DefaultKeep). keep is
// capped at max_keep.
func ReleaseSettings() (Releases, error) {
	r := Releases{}
	if file := UserConfigFile(); file != "" {
		f, err := readConfigFile(file, true)
		if err != nil && !os.IsNotExist(err) {
			return r, err
		}
		if f != nil && f.releases != nil {
			r = *f.releases
		}
		if f != nil && f.snapshots != nil {
			r.Snapshots = *f.snapshots
		}
		if f != nil && f.firewall != nil {
			r.Firewall = *f.firewall
		}
		if f != nil && f.gc != nil {
			r.GC = *f.gc
		}
		if f != nil && f.activity != nil {
			r.Activity = *f.activity
		}
	}
	r.Named = r.Root != ""
	if r.Root == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return r, err
		}
		r.Root = home
	}
	if strings.HasPrefix(r.Root, "~/") || r.Root == "~" {
		home, err := os.UserHomeDir()
		if err != nil {
			return r, err
		}
		r.Root = homeRoot(r.Root, home)
	}
	if err := ReleaseRootError(r.Root); err != nil {
		return r, err
	}
	if r.MaxKeep == 0 {
		r.MaxKeep = DefaultKeep
	}
	if r.Keep == 0 {
		r.Keep = DefaultKeep
	}
	r.Keep = min(r.Keep, r.MaxKeep)
	if r.Snapshots.MaxKeep == 0 {
		r.Snapshots.MaxKeep = DefaultKeep
	}
	if r.Firewall.Metadata == "" {
		r.Firewall.Metadata = MetadataBlock
	}
	r.GC.Containers = cmp.Or(r.GC.Containers, DefaultGCContainers)
	r.GC.BuildCache = cmp.Or(r.GC.BuildCache, DefaultGCBuildCache)
	r.Activity.MaxSize = cmp.Or(r.Activity.MaxSize, DefaultActivityMaxSize)
	r.Activity.MaxDays = cmp.Or(r.Activity.MaxDays, DefaultActivityMaxDays)
	if sr := r.Snapshots.Root; sr != "" {
		if strings.HasPrefix(sr, "~/") || sr == "~" {
			home, err := os.UserHomeDir()
			if err != nil {
				return r, err
			}
			r.Snapshots.Root = filepath.Join(home, strings.TrimPrefix(sr, "~"))
		}
		if !filepath.IsAbs(r.Snapshots.Root) {
			return r, fmt.Errorf("snapshots: root must be an absolute directory: %s", sr)
		}
	}
	return r, nil
}

// match finds name among targets: itself, else the pattern with the most
// literal characters. Two equally specific patterns are an error.
func match(envs map[string]*Target, name string) (*Target, string, error) {
	if t, ok := envs[name]; ok && !strings.Contains(name, "*") {
		return t, "", nil
	}
	best, bestKey, score, tie := (*Target)(nil), "", -1, false
	for key, t := range envs {
		if !strings.Contains(key, "*") {
			continue
		}
		re := "^" + strings.ReplaceAll(regexp.QuoteMeta(key), `\*`, `[a-z0-9-]+`) + "$"
		if !regexp.MustCompile(re).MatchString(name) {
			continue
		}
		s := len(strings.ReplaceAll(key, "*", ""))
		switch {
		case s > score:
			best, bestKey, score, tie = t, key, s, false
		case s == score:
			tie = true
		}
	}
	if tie {
		return nil, "", fmt.Errorf("target %q matches several patterns equally: make one more specific", name)
	}
	return best, bestKey, nil
}

// isPattern reports whether an environments: key is a pattern: a name
// with * standing for one or more of its characters, each * a name of its
// own (pr-*, *-eu, pr-*-eu, but not pr--*).
func isPattern(key string) bool {
	return strings.Contains(key, "*") && envName.MatchString(strings.ReplaceAll(key, "*", "x"))
}

// patternName is the name a pattern's server variables use: its literal
// parts, without * and the - next to it (pr-*: pr, pr-*-eu: pr-eu); "" for
// "*" alone.
func patternName(pattern string) string {
	var parts []string
	for _, p := range strings.Split(pattern, "*") {
		if p = strings.Trim(p, "-"); p != "" {
			parts = append(parts, p)
		}
	}
	return strings.Join(parts, "-")
}

// InstanceServerVar is the variable naming the server of an instance's
// environment, of a pattern's by its patternName, or of any of its
// environments for env "": DEVOPSY_SERVER_, the instance, __ and the
// environment, each as in EnvironmentVar (eu and prod:
// DEVOPSY_SERVER_EU__PROD; eu alone: DEVOPSY_SERVER_EU__).
// Names never hold __ (uids.NameRe), so it never reads as another
// instance's or environment's.
func InstanceServerVar(instance, env string) string {
	return ServerVar + "_" + varPart(instance) + "__" + varPart(env)
}

// ServerVars are the variables that name the server of instance's ("" for
// none) environment env, matched by pattern ("" for none), the first set
// winning: the instance's environment, the instance's pattern, the
// instance at any environment, the environment at any instance, the
// pattern at any instance, then DEVOPSY_SERVER.
func ServerVars(instance, env, pattern string) []string {
	var vars []string
	name := patternName(pattern)
	if instance != "" {
		vars = append(vars, InstanceServerVar(instance, env))
		if name != "" {
			vars = append(vars, InstanceServerVar(instance, name))
		}
		vars = append(vars, InstanceServerVar(instance, ""))
	}
	vars = append(vars, EnvironmentVar(env))
	if name != "" {
		vars = append(vars, EnvironmentVar(name))
	}
	return append(vars, ServerVar)
}

// Servers lists the servers a project's environments name, without an
// address, in environ (KEY=value): DEVOPSY_SERVER, the instances' at any
// environment (DEVOPSY_SERVER_<INSTANCE>__), then each environment's
// variable (a pattern's, DEVOPSY_SERVER_PR for pr-*) and its instances'
// (DEVOPSY_SERVER_<INSTANCE>__PR). No config lists the instances, so
// their variables are found by name. Each once, in that order.
func Servers(projectDir string, environ []string) ([]string, error) {
	c, err := LoadConfig(projectDir)
	if err != nil {
		return nil, err
	}
	values := map[string]string{}
	var names []string
	for _, kv := range environ {
		if k, v, ok := strings.Cut(kv, "="); ok {
			values[k] = v
			names = append(names, k)
		}
	}
	sort.Strings(names)
	vars := []string{ServerVar}
	instanceVars := func(suffix string) {
		for _, n := range names {
			rest, server := strings.CutPrefix(n, ServerVar+"_")
			if inst, ok := strings.CutSuffix(rest, suffix); server && ok && varPartRe.MatchString(inst) {
				vars = append(vars, n)
			}
		}
	}
	instanceVars("__")
	keys := make([]string, 0, len(c.Environments))
	for k := range c.Environments {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		name := k
		if strings.Contains(k, "*") {
			if name = patternName(k); name == "" {
				continue
			}
		}
		vars = append(vars, EnvironmentVar(name))
		instanceVars("__" + varPart(name))
	}
	var servers []string
	for _, name := range vars {
		if v := values[name]; v != "" && !slices.Contains(servers, v) {
			servers = append(servers, v)
		}
	}
	return servers, nil
}

// ServerVar is the default server; ServerVar_<ENVIRONMENT> one
// environment's (EnvironmentVar).
const ServerVar = "DEVOPSY_SERVER"

// InstanceVar is the instance when the address names none.
const InstanceVar = "DEVOPSY_INSTANCE"

// EnvironmentVar is the variable naming an environment's server at any
// instance: DEVOPSY_SERVER_ and its varPart (staging-eu:
// DEVOPSY_SERVER_STAGING_EU).
func EnvironmentVar(name string) string {
	return ServerVar + "_" + varPart(name)
}

// varPartRe is what varPart makes of a name (uids.NameRe).
var varPartRe = regexp.MustCompile(`^[A-Z0-9]+(_[A-Z0-9]+)*$`)

// varPart is a name as part of a variable: upper case, anything but
// letters and digits as "_".
func varPart(name string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z':
			return r - 'a' + 'A'
		case r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			return r
		}
		return '_'
	}, name)
}

// ReleasesHere reports whether release and rollback may run for t from the
// project whose .devopsy/ is projectDir ("" outside a project). A project's
// own targets always may. A user-level target belongs to no project, so
// only from its source: anywhere else, release would upload whatever
// project devopsy runs in to it.
func (t *Target) ReleasesHere(projectDir string) (bool, string) {
	if !t.User {
		return true, ""
	}
	if t.Source == "" {
		return false, fmt.Sprintf("@%s is an alias (%s) without source: release and rollback need source: <the project's directory> on it", t.Alias, UserConfigFile())
	}
	want := t.SourceDir()
	current := ""
	if projectDir != "" {
		current = filepath.Dir(projectDir)
	}
	if current != "" && samePath(current, want) {
		return true, ""
	}
	if current == "" {
		current = "outside a project"
	}
	return false, fmt.Sprintf("@%s releases only from its source, %s (%s); this project: %s", t.Alias, t.Source, UserConfigFile(), current)
}

// SourceDir is an alias's source, with "~/" expanded; "" when it
// has none.
func (t *Target) SourceDir() string {
	dir := t.Source
	if home, err := os.UserHomeDir(); err == nil && (dir == "~" || strings.HasPrefix(dir, "~/")) {
		dir = filepath.Join(home, strings.TrimPrefix(dir, "~"))
	}
	return dir
}

// samePath compares two directories after resolving symbolic links.
func samePath(a, b string) bool {
	resolve := func(p string) string {
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		if r, err := filepath.EvalSymlinks(p); err == nil {
			p = r
		}
		return filepath.Clean(p)
	}
	return resolve(a) == resolve(b)
}

// ComposeName is the compose project name of t's environment:
// <project>[-<instance>]-<environment>, "" when t has no project. Never
// from the server or the path.
func (t *Target) ComposeName() string {
	if t.Project == nil || t.Project.Name == "" {
		return ""
	}
	parts := []string{t.Project.Name}
	if t.Instance != "" {
		parts = append(parts, t.Instance)
	}
	parts = append(parts, strings.ToLower(t.Name))
	return strings.Join(parts, "-")
}

// Targets lists what @ can name from projectDir ("" outside a project): the
// project's environments, then the user-level aliases (User set, Source and
// Address their to:), each by name. Patterns are left out. For completion
// and --debug.
func Targets(projectDir string) []*Target {
	c, err := LoadConfig(projectDir)
	if err != nil {
		return nil
	}
	var out []*Target
	for n, t := range c.Environments {
		if strings.Contains(n, "*") {
			continue
		}
		t.Name = n
		out = append(out, t)
	}
	for n, a := range c.Aliases {
		out = append(out, &Target{Name: n, User: true, Alias: n, Source: a.Source, Address: a.To})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].User != out[j].User {
			return !out[i].User
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// Patterns lists the environment patterns of projectDir, sorted.
func Patterns(projectDir string) []string {
	c, err := LoadConfig(projectDir)
	if err != nil {
		return nil
	}
	var out []string
	for n := range c.Environments {
		if strings.Contains(n, "*") {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

// AddressError is an address typed that is none by its grammar (@, @a/b/c, an instance or a
// server of the wrong shape): the command line's mistake, a usage error. An alias or an
// environment that is not configured, or an alias's to:, is none.
type AddressError struct{ Err error }

func (e *AddressError) Error() string { return e.Err.Error() }
func (e *AddressError) Unwrap() error { return e.Err }

// NoEnvironmentError is an address naming an environment the project does not have: config,
// unless the name is a server's, typed alone where an environment is needed (an address
// missing, as @<server>: is).
type NoEnvironmentError struct{ Err error }

func (e *NoEnvironmentError) Error() string { return e.Err.Error() }
func (e *NoEnvironmentError) Unwrap() error { return e.Err }

// Parts of an address: @[<server>:][<instance>/]<environment>.
type address struct {
	server, instance, env string
	// instanceSet is set when the address has a "/": an empty instance
	// then means none, whatever DEVOPSY_INSTANCE says.
	instanceSet bool
}

func parseAddress(s string) (address, error) {
	var a address
	if err := braceError(s); err != nil {
		return a, err
	}
	rest := s
	// The last ':', since the instance and environment have none: a
	// server may (a port, an IPv6 address).
	if i := strings.LastIndex(s, ":"); i >= 0 {
		a.server, rest = s[:i], s[i+1:]
		if a.server == "" {
			return a, fmt.Errorf("@%s: the server before : is empty", s)
		}
	}
	if j := strings.LastIndex(rest, "/"); j >= 0 {
		a.instance, a.instanceSet, rest = rest[:j], true, rest[j+1:]
		if a.instance != "" && !nameRe.MatchString(a.instance) {
			return a, fmt.Errorf("@%s: instance %q: lowercase letters, digits and -", s, a.instance)
		}
	}
	a.env = rest
	// An alias's name or an environment's, which loadTarget checks once
	// it knows which.
	if !aliasRe.MatchString(a.env) {
		if aliasRe.MatchString(strings.ToLower(a.env)) {
			return a, fmt.Errorf("@%s: environment %q: names are lowercase", s, a.env)
		}
		return a, fmt.Errorf("@%s: not an address: @[<server>:][<instance>/]<environment>", s)
	}
	return a, nil
}

// braceError refuses an address holding a brace, which no name devopsy takes holds: a hint's
// placeholder copied unchanged (report.Placeholders), named with what goes in its place, before
// the address's grammar reads it or ssh gets it as a server.
func braceError(addr string) error { return braceErrorBy(addr, "type") }

// braceErrorBy is braceError for an address put in its place by verb: typed on a command line,
// or written in a file (an alias's to:).
func braceErrorBy(addr, verb string) error {
	addr = "@" + addr
	// A server's address ends with its colon already, which then parts it from the words.
	at := addr + ":"
	if strings.HasSuffix(addr, ":") {
		at = addr
	}
	return placeholderError(at, addr, verb)
}

// BraceError is braceError for the operator's address as typed (what follows @), an
// AddressError for a usage error: refused before anything reads it otherwise.
func BraceError(addr string) error {
	if err := braceError(addr); err != nil {
		return &AddressError{err}
	}
	return nil
}

// placeholderError refuses s holding a brace, which no address, server or name devopsy takes
// holds, said as at (s as its message names it, ending with its colon), a placeholder named
// with what goes in its place, put there by verb (type, write): the one check of an address
// typed (braceError) and a server a variable holds (ServerError).
func placeholderError(at, s, verb string) error {
	if !strings.ContainsAny(s, "{}") {
		return nil
	}
	f := &report.Failure{Msg: at + " no address holds a brace"}
	if p, ok := report.PlaceholderIn(s); ok {
		f.Msg = at + " " + p.Word + " is a placeholder"
		f.Remedies = []report.Remedy{report.Fix(verb + " " + p.InPlace())}
	}
	return f
}

// LoadTarget resolves an address (what follows @) for a command.
//
// What the address leaves out comes from variables: the server from
// EnvironmentVar(environment), then ServerVar; the instance from
// InstanceVar. They are read from the caller's
// environment, then from projectEnv (the project's .devopsy/.env; nil for
// none), never for an alias.
func LoadTarget(projectDir, addr string, projectEnv func(string) (string, bool)) (*Target, error) {
	return loadTarget(projectDir, addr, projectEnv, true)
}

// ServerTarget resolves an address for a command that needs only a server
// (cli.ServerScope). <server>: names one alone. A bare name is, as for
// LoadTarget, the project's environment (exact, or a pattern's) or an
// alias, else a server. Anything else resolves as for DescribeTarget, so
// no instance is needed, but a server is. A server named alone gives a
// target without Name, its Project the checkout's (nil without one).
func ServerTarget(projectDir, addr string, projectEnv func(string) (string, bool)) (*Target, error) {
	if err := braceError(addr); err != nil {
		return nil, &AddressError{err}
	}
	c, err := LoadConfig(projectDir)
	if err != nil {
		return nil, err
	}
	server := ""
	if s, ok := strings.CutSuffix(addr, ":"); ok && !strings.Contains(s, "/") {
		if s == "" {
			return nil, &AddressError{fmt.Errorf("@%s: no server before the :", addr)}
		}
		if err := ServerError(s); err != nil {
			return nil, &AddressError{err}
		}
		server = s
	} else if !strings.ContainsAny(addr, ":/") {
		_, alias := c.Aliases[addr]
		env, _, err := match(c.Environments, addr)
		if !alias && env == nil && err == nil {
			server = addr
		}
	}
	if server != "" {
		t := &Target{Host: server, From: map[string]string{"server": "the address"}}
		if c.Project != nil && c.Project.Name != "" {
			t.Project = c.Project
		}
		return t, nil
	}
	t, err := DescribeTarget(projectDir, addr, projectEnv)
	if err != nil {
		return nil, err
	}
	if t.Host == "" {
		return nil, noServer(addr, t.Instance, t.Name)
	}
	return t, nil
}

// DescribeTarget is LoadTarget for --debug: a missing server or required
// instance is shown, not an error.
func DescribeTarget(projectDir, addr string, projectEnv func(string) (string, bool)) (*Target, error) {
	return loadTarget(projectDir, addr, projectEnv, false)
}

func loadTarget(projectDir, addr string, projectEnv func(string) (string, bool), strict bool) (*Target, error) {
	c, err := LoadConfig(projectDir)
	if err != nil {
		return nil, err
	}
	a, err := parseAddress(addr)
	if err != nil {
		return nil, &AddressError{err}
	}

	// A bare name: the project's environment of that exact name, else an
	// alias, else the project's patterns.
	var alias *Alias
	aliasName := ""
	bare := !strings.ContainsAny(addr, ":/")
	if _, exact := c.Environments[addr]; bare && !exact {
		if al, ok := c.Aliases[addr]; ok {
			alias, aliasName = &al, addr
		}
	}
	// The config the target resolves in: the checkout's, or an alias's.
	in := c
	if alias != nil {
		if err := braceErrorBy(alias.To, "write"); err != nil {
			return nil, fmt.Errorf("alias %s: %w", aliasName, err)
		}
		if a, err = parseAddress(alias.To); err != nil {
			return nil, fmt.Errorf("alias %s: %w", aliasName, err)
		}
		// An alias's instance is its to:'s, never DEVOPSY_INSTANCE's.
		a.instanceSet = true
		projectEnv = nil
		in = &Config{}
		switch {
		case alias.Source != "":
			src := &Target{Source: alias.Source}
			sc, err := LoadConfig(filepath.Join(src.SourceDir(), ".devopsy"))
			if err != nil {
				return nil, err
			}
			if sc.Project == nil || sc.Project.Name == "" {
				return nil, fmt.Errorf("alias %s: its source, %s, has no project: in .devopsy/config.yaml", aliasName, alias.Source)
			}
			in = sc
		case alias.Project != "":
			if !nameRe.MatchString(alias.Project) {
				return nil, fmt.Errorf("alias %s: project: lowercase letters, digits and -", aliasName)
			}
			// No config to say: the project alone, with instances when to: names one.
			in = &Config{Project: &Project{Name: alias.Project, Instances: a.instance != ""}}
		default:
			return nil, fmt.Errorf("alias %s: needs source: (the project's checkout) or project: (its name)", aliasName)
		}
	}
	if !envName.MatchString(a.env) {
		err := fmt.Errorf("@%s: environment %q: lowercase letters, digits and - between them", addr, a.env)
		switch {
		case alias != nil:
			return nil, err
		case !bare:
			// With a server or an instance it can only be an environment's: none by its grammar.
			return nil, &AddressError{err}
		case in.Project != nil && in.Project.Name != "":
			// A bare name could be an alias's: one that names nothing configured.
			return nil, &NoEnvironmentError{err}
		}
		// Bare, with no project: the next says it is no alias either.
	}
	if project := in.Project; project == nil || project.Name == "" {
		if projectDir == "" && alias == nil {
			names := make([]string, 0, len(c.Aliases))
			for n := range c.Aliases {
				names = append(names, n)
			}
			sort.Strings(names)
			aliases := ""
			if len(names) > 0 {
				aliases = " (aliases: " + strings.Join(names, ", ") + ")"
			}
			return nil, fmt.Errorf("@%s: not in a devopsy project, and no alias %q in %s%s", addr, addr, UserConfigFile(), aliases)
		}
		return nil, fmt.Errorf("set project: (its name on servers) in %s", filepath.Join(projectDir, ConfigFile))
	}

	t, err := resolveTarget(in, a, addr, alias, aliasName, projectEnv, strict, false)
	if err != nil {
		return nil, err
	}
	t.Typed = addr
	// The parent, one level: at the child's instance, on the server its
	// variables name. Its own parent is never resolved: a sync only needs the
	// parent. Under DescribeTarget it may have no server, and stays nil
	// when it cannot be resolved.
	if t.Parent != "" {
		pa := address{env: t.Parent, instance: t.Instance, instanceSet: true}
		p, err := resolveTarget(in, pa, pa.instance+"/"+pa.env, alias, aliasName, projectEnv, strict, true)
		if err != nil && strict {
			t.ParentErr = fmt.Errorf("environment %s: parent %s: %w", t.Name, t.Parent, err)
			if ns := (noParentServer{}); errors.As(err, &ns) {
				// Reported as a sentence: "dev's parent, prod, has no
				// server". Any other failure stays wrapped, its details and
				// fixes with it.
				t.ParentErr = &report.Failure{Msg: fmt.Sprintf("%s's parent, %s, %s", t.Name, t.Parent, ns.Msg), Details: ns.Details, Remedies: ns.Remedies}
			}
		}
		t.ParentTarget = p
	}
	return t, nil
}

// noParentServer is a parent's missing server, which loadTarget says as a
// sentence about the child.
type noParentServer struct{ *report.Failure }

// resolveTarget resolves address a in c, the config of its project (the project alone, with
// no environments defined, for an alias without source), for loadTarget; addr is how errors
// show it. A parent's server comes from its variables only, never from
// its child's: a guess would copy the wrong data.
func resolveTarget(c *Config, a address, addr string, alias *Alias, aliasName string, projectEnv func(string) (string, bool), strict, parent bool) (*Target, error) {
	project, envs := c.Project, c.defined
	// The environment: defined, or matched by a pattern. An alias without
	// source has no config: any environment, nothing to release.
	var found *Target
	pattern := ""
	if envs != nil || alias == nil || alias.Source != "" {
		var err error
		if found, pattern, err = match(envs, a.env); err != nil {
			return nil, err
		}
		if found == nil {
			names := make([]string, 0, len(envs))
			for n := range envs {
				names = append(names, n)
			}
			sort.Strings(names)
			if len(names) == 0 {
				return nil, &NoEnvironmentError{fmt.Errorf("no environment %q in %s, which has no environments yet (add one under environments)", a.env, filepath.Join(project.Dir, ConfigFile))}
			}
			return nil, &NoEnvironmentError{fmt.Errorf("no environment %q in %s (environments: %s)", a.env, filepath.Join(project.Dir, ConfigFile), strings.Join(names, ", "))}
		}
	}

	lookup := func(k string) (string, string) {
		if v, ok := os.LookupEnv(k); ok && v != "" {
			return v, k
		}
		if projectEnv != nil {
			if v, ok := projectEnv(k); ok && v != "" {
				return v, k + " in .devopsy/.env"
			}
		}
		return "", ""
	}

	// The instance.
	instance, from := a.instance, "the address"
	if !a.instanceSet {
		instance, from = lookup(InstanceVar)
		if instance != "" && !nameRe.MatchString(instance) {
			return nil, fmt.Errorf("%s=%s: lowercase letters, digits and -", InstanceVar, instance)
		}
	}
	switch {
	case instance != "" && !project.Instances:
		return nil, fmt.Errorf("%s has no instances (instances: true in %s turns them on), but %s names %s", project.Name, ConfigFile, from, instance)
	case strict && instance == "" && project.Instances:
		return nil, needsInstance(project.Name, a.env)
	}

	// What it comes to, once its instance is known: its own keys over its instance's entry
	// over defaults:.
	var t Target
	if found != nil {
		t = *c.layered(found, instance)
		t.Pattern = pattern
	}
	t.Name = a.env
	t.Project = project
	defined := t.From
	t.From = map[string]string{}
	for k, v := range defined {
		t.From[k] = v
	}
	if alias != nil {
		// The alias names the child: a parent's hints name its own
		// address.
		t.User = true
		if !parent {
			t.Alias, t.Source = aliasName, alias.Source
		}
	}
	t.Instance = instance
	if instance != "" {
		t.From["instance"] = from
	}

	// The server: the address, else the first of ServerVars set.
	if a.server != "" {
		t.Host, t.From["server"] = a.server, "the address"
	} else {
		for _, name := range ServerVars(instance, a.env, t.Pattern) {
			if v, k := lookup(name); v != "" {
				t.Host, t.From["server"] = v, k
				break
			}
		}
	}
	if err := ServerError(t.Host); err != nil {
		// The address's own server is the command line's; a variable's or an alias's is config.
		if alias == nil && a.server != "" {
			return nil, &AddressError{err}
		}
		return nil, err
	}
	// Strict only: help resolves leniently, and never refuses for ssh's
	// settings. A parent's refusal goes into its child's ParentErr, so
	// whatever reaches the parent (a sync, --inherit) is refused, and
	// nothing else is.
	if strict {
		if err := PortError(t.Host); err != nil {
			return nil, err
		}
	}
	if strict && t.Host == "" {
		if parent {
			line := EnvironmentVar(a.env) + "=" + report.ServerPlaceholder.Word
			set := report.Naming("set "+a.env+"'s server in .devopsy/.env, as the templates do, or before one command:", report.ServerPlaceholder)
			// Never the child's server: a guess could sync the wrong data.
			return nil, noParentServer{&report.Failure{
				Msg:      "has no server",
				Details:  []string{"devopsy reads a parent's server from variables only: it never takes it from the child's address, since the parent can live on another server"},
				Remedies: []report.Remedy{report.Fix(set + " " + line + " (or " + ServerVar + " for every environment)")},
			}}
		}
		return nil, noServer(addr, instance, a.env)
	}

	dir := project.Name
	t.Levels = []Level{{Name: "project", Dir: dir, Link: "project.env"}}
	if instance != "" {
		dir += "/" + instance
		t.Levels = append(t.Levels, Level{Name: "instance", Dir: dir, Link: "instance.env"})
	} else if !strict && project.Instances {
		dir += "/" + instanceUnknown
	}
	t.Path = dir + "/" + a.env
	t.From["path"] = "<project>[/<instance>]/<environment>, under the server's release root"

	if t.Releases != nil && t.Releases.Keep > 0 {
		t.Keep = t.Releases.Keep
	} else if project.Keep > 0 {
		t.Keep = project.Keep
		t.From["keep"] = "releases: in " + filepath.Join(project.Dir, ConfigFile)
	}
	var manual, release *SnapshotKind
	if t.Snapshots != nil {
		manual, release = t.Snapshots.Manual, t.Snapshots.Release
	}
	t.SnapshotsManual = resolveSnapshots(manual, DefaultManualSnapshots)
	t.SnapshotsRelease = resolveSnapshots(release, DefaultReleaseSnapshots)
	// A release's snapshot belongs to the release it replaces, which a
	// keep of 1 prunes with this very release: it would go at the end of
	// its own tar.
	if t.SnapshotsRelease.Enabled && t.Keep == 1 {
		return nil, fmt.Errorf("environment %q: releases: keep: 1 with release snapshots on would remove each snapshot with the release it belongs to: keep 2 or more", a.env)
	}
	t.SnapshotsMirror = t.Snapshots != nil && t.Snapshots.Mirror != nil && *t.Snapshots.Mirror
	switch t.Mode {
	case "":
		// Build works for every project, image only for those that never
		// build: a wrong build uploads extra files, a wrong image fails.
		t.Mode = ModeBuild
		t.From["mode"] = "devopsy's default"
	case ModeImage, ModeBuild:
	default:
		return nil, fmt.Errorf("environment %q: mode must be %q or %q", a.env, ModeImage, ModeBuild)
	}
	// Each key by where it is set (defaults:, the instance's entry, the environment): an
	// entry's bad key refuses only its instance's targets, and the message says where to fix it.
	for _, k := range slices.Sorted(maps.Keys(t.Env)) {
		if !varName.MatchString(k) {
			return nil, fmt.Errorf("environment %q: env (%s): %q is not a variable name", a.env, OriginWords(t.EnvOrigin(k)), k)
		}
		if err := uids.Reserved(k); err != nil {
			return nil, fmt.Errorf("environment %q: env (%s): %w", a.env, OriginWords(t.EnvOrigin(k)), err)
		}
	}
	t.Address = t.Host + ":"
	if t.Instance != "" {
		t.Address += t.Instance + "/"
	}
	t.Address += t.Name
	return &t, nil
}

// ConfigTarget is environment name at instance ("" for none) as the config at projectDir (a
// .devopsy/) defines it, layered and checked as an address's target is (resolveTarget), with
// no server and no parent resolved: for a devopsy on a server reading a config for the
// environment it runs in, which is not the one the config was released for (a snapshot's,
// restored into another target). It refuses as an address does: no such environment, an
// instance where the project has none, none where it needs one.
func ConfigTarget(projectDir, instance, name string) (*Target, error) {
	c, err := LoadConfig(projectDir)
	if err != nil {
		return nil, err
	}
	if c.Project == nil || c.Project.Name == "" {
		return nil, fmt.Errorf("set project: (its name on servers) in %s", filepath.Join(projectDir, ConfigFile))
	}
	addr := name
	if instance != "" {
		addr = instance + "/" + name
	}
	t, err := resolveTarget(c, address{env: name, instance: instance, instanceSet: true}, addr, nil, "", nil, false, false)
	if err != nil {
		return nil, err
	}
	return t, InstanceMissing(t)
}

// ReleaseEnvironment is the environment a release was made for, as the
// release's own config defines it: the name in its target.env, its
// config.yaml, defaults applied. --rollback, the restart after a failed
// run step and --destroy run its steps, never the checkout's, which may
// have changed since or be another branch's.
func ReleaseEnvironment(projectDir string) (*Target, error) {
	c, name, err := releaseConfig(projectDir)
	if err != nil {
		return nil, err
	}
	t, _, err := match(c.Environments, name)
	if err != nil {
		return nil, err
	}
	if t == nil {
		return nil, fmt.Errorf("the release's config has no environment %s", name)
	}
	named := *t
	named.Name = name
	return &named, nil
}

// releaseConfig is a release's own config and the environment it was made for, the name in
// its target.env (ReleasePlaceOf).
func releaseConfig(projectDir string) (*Config, string, error) {
	place, file, err := ReleasePlaceOf(projectDir)
	if err != nil {
		return nil, "", err
	}
	name := place.Environment
	if name == "" {
		return nil, "", fmt.Errorf("%s names no environment (DEVOPSY_ENVIRONMENT)", file)
	}
	c, err := LoadConfig(projectDir)
	if err != nil {
		return nil, "", err
	}
	return c, name, nil
}

// Inherits is what environment name takes from its parent by c: the keys its parent's
// inherit: names, none without a parent. A child loads and writes of what it inherits these
// keys alone (cli's envFiles, cmd/devopsy's inheritVars): what another server sends (its
// release's inherit:, the keys in a file it wrote) never chooses them.
func (c *Config) Inherits(name string) ([]string, error) {
	t, _, err := match(c.Environments, name)
	if err != nil || t == nil || t.Parent == "" {
		return nil, err
	}
	if p := c.Environments[t.Parent]; p != nil {
		return p.Inherit, nil
	}
	return nil, nil
}

// InstancesMap says whether the config a release of the checkout in projectDir carries (its
// config.yaml, never config.local.yaml, as Inherits reads it) writes instances: as a map, an
// empty one included: what the server's devopsy must know to read the release's config
// (InstanceEnvFeature).
func InstancesMap(projectDir string) (bool, error) {
	f, err := readConfigFile(filepath.Join(projectDir, ConfigFile), false)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return f.instancesMap, nil
}

// Inherits is Config.Inherits by the config a release of the checkout in projectDir carries:
// its config.yaml, never config.local.yaml, which stays on its machine, so the write takes what
// the release's loader will.
func Inherits(projectDir, name string) ([]string, error) {
	c, err := loadConfig(projectDir, ConfigFile)
	if err != nil {
		return nil, err
	}
	return c.Inherits(name)
}

// ReleaseInherits is Config.Inherits for the environment a release was made for, by its own
// config.
func ReleaseInherits(projectDir string) ([]string, error) {
	c, name, err := releaseConfig(projectDir)
	if err != nil {
		return nil, err
	}
	return c.Inherits(name)
}

// noServer is the refusal of an address with no server, addr as typed:
// the server in the address (said in words: its server is the one thing unknown), or the
// variable that names it, for every environment, env's, or instance's env's.
func noServer(addr, instance, env string) error {
	set := "set " + ServerVar + ", or " + EnvironmentVar(env) + " for " + env + " alone"
	if instance != "" {
		set = "set " + ServerVar + ", " + EnvironmentVar(env) + " for " + env + " at any instance, " + InstanceServerVar(instance, "") + " for " + instance + " at any environment, or " + InstanceServerVar(instance, env) + " for " + instance + "/" + env + " alone"
	}
	return &report.Failure{Msg: "no server for @" + addr, Remedies: []report.Remedy{
		report.Fix("name its server in the address, before a colon " + report.Example("@vm1:"+addr)),
		report.Fix(set),
	}}
}
