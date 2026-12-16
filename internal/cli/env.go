package cli

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/compose-spec/compose-go/v2/dotenv"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// The environment devopsy builds for a project: its variables, each with where it was set, and
// .env files.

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
	// Origin is, for a line a release's target.env has from the config, the words of where
	// the config sets it (OriginMarker), "" for any other and for a release written without
	// them.
	Origin string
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

// Source is the definition k's value comes from (the caller's environment or a file's line),
// false when nothing defines it.
func (e *Env) Source(k string) (EnvDef, bool) {
	defs := e.trace(k)
	if len(defs) == 0 {
		return EnvDef{}, false
	}
	return defs[0], true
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
func LoadDotenv(env *Env, file string) error { return loadDotenv(env, file, nil) }

// loadDotenv is LoadDotenv, with taken the keys only, when it is not nil: of a file another
// server wrote (envFiles' elsewhere), the keys its release takes (takenFrom).
func loadDotenv(env *Env, file string, taken []string) error {
	if _, err := os.Stat(file); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	vars, err := dotenv.ReadFile(file, env.Lookup)
	if err != nil {
		return &ExitError{Code: 1, Err: fmt.Errorf("%s: %w", file, err)}
	}
	if taken != nil {
		maps.DeleteFunc(vars, func(k, _ string) bool { return !slices.Contains(taken, k) })
	}
	return setDotenv(env, file, vars)
}

// takenFrom is what a file another server wrote sets in projectDir: the keys the release's own
// config takes from its parent (remote.ReleaseInherits), none outside a release, so the other
// server's choice of keys (a parent's DOCKER_CONFIG, which would run a plugin from its data as
// this server's user) never counts. Read only when file exists, never empty.
func takenFrom(projectDir, file string) ([]string, error) {
	if _, err := os.Stat(file); err != nil || !InRelease(projectDir) {
		return []string{}, nil
	}
	names, err := remote.ReleaseInherits(projectDir)
	if err != nil {
		return nil, &ExitError{Code: 1, Err: fmt.Errorf("the release's inherit: %w", err)}
	}
	return append([]string{}, names...), nil
}

// setDotenv sets what file defined, below what env has.
func setDotenv(env *Env, file string, vars map[string]string) error {
	// A release's devopsy-target.env ends with what it imported, and names over each line
	// from the config where the config sets it.
	imported, origins := map[string]string{}, map[string]string{}
	if b := filepath.Base(file); b == remote.TargetEnvFile || b == remote.TargetReloadFile {
		if data, err := os.ReadFile(file); err == nil {
			own, after, ok := strings.Cut(string(data), ImportedMarker)
			if ok {
				imported, _ = dotenv.UnmarshalWithLookup(after, nil)
			}
			origins = targetOrigins(own)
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
		kind, origin := EnvFile, origins[k]
		if _, ok := imported[k]; ok {
			kind, origin = EnvImported, ""
		}
		env.defs[k] = append(env.defs[k], EnvDef{Kind: kind, Source: file, Value: vars[k], Origin: origin})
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
