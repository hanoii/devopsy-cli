package cli

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// EnvTraceFlag is the hidden `devopsy --env-trace [<KEY>...]`, run in a
// release (or a plain directory) on a server: TraceEnv as JSON
// (EnvTrace), for what --vars says about a variable's value and where it
// comes from. --debug env prints the same trace for people.
const EnvTraceFlag = "--env-trace"

// The levels of an EnvDef (Level), nearest first as the loader reads
// them.
const (
	LevelCaller   = "caller"
	LevelDevopsy  = "devopsy"
	LevelEnv      = "env"
	LevelInherit  = "inherit"
	LevelInstance = "instance"
	LevelProject  = "project"
	LevelTarget   = "target"
	LevelImported = "imported"
	LevelComputed = "computed"
)

// Level is where d comes from, by what the loader read (loadProject):
// the environment's own .env (shared/.env on a server, a plain
// directory's .devopsy/.env, a restore's pending one), its inherited
// variables, the instance's or the project's .env, the release's
// devopsy-target.env and what it imported, the env capability, devopsy
// itself or the caller's environment.
func (d EnvDef) Level() string {
	switch d.Kind {
	case EnvCaller:
		return LevelCaller
	case EnvDevopsy:
		return LevelDevopsy
	case EnvImported:
		return LevelImported
	case EnvComputed:
		return LevelComputed
	}
	switch base := filepath.Base(d.Source); {
	case base == remote.InheritFile || strings.HasPrefix(base, ".devopsy-sync.inherit."):
		return LevelInherit
	case base == "instance.env":
		return LevelInstance
	case base == "project.env":
		return LevelProject
	case base == remote.TargetEnvFile || base == remote.TargetReloadFile:
		return LevelTarget
	}
	return LevelEnv
}

// EnvTraced is EnvTrace's output: the environment's parent (its
// DEVOPSY_PARENT), and each variable's definitions by precedence, the
// first its value.
type EnvTraced struct {
	Parent string         `json:"parent,omitempty"`
	Vars   []EnvTracedVar `json:"vars"`
}

// EnvTracedVar is a variable and its definitions; none: not set.
type EnvTracedVar struct {
	Name string         `json:"name"`
	Defs []EnvTracedDef `json:"defs"`
}

// EnvTracedDef is one definition: its Level and value, and for a line the release has from
// the config where the config sets it (EnvDef.Origin). The value is
// bytes, which JSON carries in base64: as a string, JSON would replace
// what is not UTF-8 (a value in Latin-1) and --vars get print another.
type EnvTracedDef struct {
	Level  string `json:"level"`
	Value  []byte `json:"value"`
	Origin string `json:"origin,omitempty"`
}

// EnvTrace is TraceEnv for the names given (every variable --env prints
// without), as one line of JSON: values unmasked, since --vars get
// prints them and the rest only names levels.
func EnvTrace(cwd string, environ, names []string) ([]byte, error) {
	// The parent's name too, which says where inherited values come
	// from: asked for with the rest, so the env capability runs once.
	asked := names
	if len(names) > 0 && !slices.Contains(names, "DEVOPSY_PARENT") {
		asked = append(slices.Clone(names), "DEVOPSY_PARENT")
	}
	_, vars, _, err := TraceEnv(cwd, environ, asked)
	if err != nil {
		return nil, err
	}
	out := EnvTraced{Vars: []EnvTracedVar{}}
	for i, v := range vars {
		if v.Name == "DEVOPSY_PARENT" && len(v.Defs) > 0 {
			out.Parent = v.Defs[0].Value
		}
		if len(names) > 0 && i >= len(names) {
			break
		}
		tv := EnvTracedVar{Name: v.Name, Defs: []EnvTracedDef{}}
		for _, d := range v.Defs {
			tv.Defs = append(tv.Defs, EnvTracedDef{Level: d.Level(), Value: []byte(d.Value), Origin: d.Origin})
		}
		out.Vars = append(out.Vars, tv)
	}
	return json.Marshal(out)
}

// ParseEnvTrace reads EnvTrace's output, another machine's: the words of it a message says
// (the parent's name, a definition's level and origin) are each kept on one line
// (report.OnOneLine), here for every reader. A value stays as it came.
func ParseEnvTrace(b []byte) (EnvTraced, error) {
	var t EnvTraced
	if err := json.Unmarshal(b, &t); err != nil {
		return t, err
	}
	t.Parent = report.OnOneLine(t.Parent)
	for _, v := range t.Vars {
		for i := range v.Defs {
			v.Defs[i].Level = report.OnOneLine(v.Defs[i].Level)
			v.Defs[i].Origin = report.OnOneLine(v.Defs[i].Origin)
		}
	}
	return t, nil
}

// Lookup returns name's definitions, nil when it is not set.
func (t EnvTraced) Lookup(name string) []EnvTracedDef {
	for _, v := range t.Vars {
		if v.Name == name {
			return v.Defs
		}
	}
	return nil
}

// LevelSays is where the value of definition d comes from, after "the value":
// own is the environment's own file as messages name it, parent its parent's name. A value
// the release has from the config names where the config sets it (d.Origin), and the config
// alone in a release written without origins.
func LevelSays(d EnvTracedDef, own, parent string) string {
	switch d.Level {
	case LevelEnv:
		return "from " + own
	case LevelInherit:
		if parent == "" {
			return "inherited from its parent (shared/" + remote.InheritFile + ")"
		}
		return "inherited from " + parent + " (shared/" + remote.InheritFile + ")"
	case LevelInstance:
		return "from the instance's .env"
	case LevelProject:
		return "from the project's .env"
	case LevelTarget:
		return "from " + ConfigSays(d.Origin)
	case LevelImported:
		return "imported by its release"
	case LevelComputed:
		return "computed by the env capability"
	case LevelDevopsy:
		return "set by devopsy"
	case LevelCaller:
		return "from the session's environment"
	}
	return "from " + d.Level
}

// ConfigSays is how a message names where a value the release has from the config is set,
// the one wording of that level: the release's file, then where the config sets it (origin,
// an EnvDef's), the config alone for a line written without one.
func ConfigSays(origin string) string {
	return "the release's " + remote.TargetEnvFile + " (" + cmp.Or(origin, remote.ConfigFile) + ")"
}

// VarsFlag is the flag that edits level's file, the environment's own (LevelEnv), the
// instance's or the project's (LevelInstance, LevelProject, a remote.Level's Name): the one
// place a level becomes its flag.
func VarsFlag(level string) string {
	if level == LevelEnv {
		return "--vars"
	}
	return "--vars-" + level
}

// HiddenValue is the warning that k, set in oursSays, has no effect on the environment the
// sentence names as on (@ and its address), where the nearer definitions override it (by precedence), each named by LevelSays,
// and its hint when an inherited value is among them: how the inherited value goes (the
// parent's inherit:, then inherit, the --inherit there as its caller offers it). Never a
// value, and its caller adds the hints of its own.
func HiddenValue(k, oursSays, on string, inherit report.Offered, nearer []EnvTracedDef, own, parent string) (msg string, hints []report.Remedy) {
	says := make([]string, 0, len(nearer))
	inherited := false
	for _, d := range nearer {
		says = append(says, "the value "+LevelSays(d, own, parent))
		inherited = inherited || d.Level == LevelInherit
	}
	verb := "overrides"
	if len(says) > 1 {
		verb = "override"
	}
	if inherited {
		from := "its parent"
		if parent != "" {
			from = parent
		}
		hints = append(hints, report.Offer(report.Hint, fmt.Sprintf("to stop inheriting it: drop %s from %s's inherit: in config.yaml and release %s, then:", k, from, from), inherit))
	}
	return fmt.Sprintf("%s in %s has no effect on %s: %s %s it", k, oursSays, on, report.JoinAnd(says), verb), hints
}

// ConfigHidden is a value a release has from the config that the server's files hide: its
// key, where the config sets it ("" in a release written without origins) and the files'
// definitions that come before it with another value, nearest first, by their levels alone,
// never a value.
type ConfigHidden struct {
	Key, Origin string
	Nearer      []EnvTracedDef
}

// hiddenConfig is, of names, each variable a release's file sets from the config that the
// server's files hide, in key order, trace giving a variable's definitions by precedence
// (Env.trace). A config line is told by its name, any line of the release's file that is
// none of devopsy's own (remote.TargetOwnLine) and no import. It is hidden when definitions
// from the environment's own file, its inherited variables, the instance's or the project's
// .env come before it and the nearest of them holds another value: with the same value the
// config's is the one in effect, and the session's environment is no file. A file that holds
// the config's own value behind one that does not is left out: its unset would take a value
// away from every environment it reaches and change nothing here.
func hiddenConfig(names []string, trace func(string) []EnvDef) []ConfigHidden {
	var out []ConfigHidden
	for _, k := range slices.Sorted(slices.Values(names)) {
		if remote.TargetOwnLine(k) {
			continue
		}
		defs := trace(k)
		i := slices.IndexFunc(defs, func(d EnvDef) bool { return d.Level() == LevelTarget })
		if i < 0 {
			continue
		}
		h := ConfigHidden{Key: k, Origin: defs[i].Origin}
		files, hidden := 0, false
		for _, d := range defs[:i] {
			switch l := d.Level(); l {
			case LevelEnv, LevelInherit, LevelInstance, LevelProject:
				differs := d.Value != defs[i].Value
				if files++; files == 1 {
					hidden = differs
				}
				if differs {
					h.Nearer = append(h.Nearer, EnvTracedDef{Level: l})
				}
			}
		}
		if hidden {
			out = append(out, h)
		}
	}
	return out
}

// sayHiddenConfig warns of each value p's release has from the config that the server's
// files hide (hiddenConfig), one warning a key: the key, where the config sets it, the
// environment by the address the operator typed (the session's, else the release's) and
// every file that comes before, in HiddenValue's words. Its hints, never fixes, the override
// maybe meant: for each hiding file, nearest first, the unset that takes its value away, an
// instance's or a project's saying it is for every environment under it, and for an
// inherited value, which no flag edits, the helper's own.
func sayHiddenConfig(p *loadedProject) {
	hidden := hiddenConfig(slices.Collect(maps.Keys(p.env.defs)), p.env.trace)
	if len(hidden) == 0 {
		return
	}
	lookup := func(k string) string { v, _ := p.env.Lookup(k); return v }
	in := p.session()
	const own = "shared/.env"
	on := "this environment"
	if in.Address != "" {
		on = "@" + in.Address
	}
	for _, h := range hidden {
		msg, inherited := HiddenValue(h.Key, ConfigSays(h.Origin), on, in.On("--inherit"), h.Nearer, own, lookup("DEVOPSY_PARENT"))
		var hints []report.Remedy
		for _, d := range h.Nearer {
			every := ""
			switch d.Level {
			case LevelInherit:
				hints = append(hints, inherited...)
				continue
			case LevelInstance, LevelProject:
				every = ", for every environment of the " + d.Level + " on this server"
			}
			hints = append(hints, report.Offer(report.Hint, "if the value "+LevelSays(d, own, "")+" is not wanted, unset it"+every+":", in.On(VarsEdit(VarsFlag(d.Level), "unset", []string{h.Key}))))
		}
		report.Say(report.WarnLevel, msg, nil, hints...)
	}
}
