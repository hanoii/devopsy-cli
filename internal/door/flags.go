package door

import (
	"maps"
	"slices"
	"strings"
)

// Verbs are what compose may be asked to do through the door, each with its
// flags and how many values each takes: a closed list, since a flag may read a
// file or change what runs.
var Verbs = map[string]map[string]int{
	"build":   {"--pull": 0, "-q": 0, "--quiet": 0, "--no-cache": 0},
	"create":  {"--no-build": 0, "--pull": 1, "--force-recreate": 0},
	"down":    {"-v": 0, "--volumes": 0, "-t": 1, "--timeout": 1, "--remove-orphans": 0, "--rmi": 1},
	"exec":    {"-T": 0, "-d": 0, "-e": 1, "--env": 1, "-w": 1, "--workdir": 1, "-u": 1, "--user": 1},
	"images":  {"-q": 0, "--format": 1},
	"kill":    {"-s": 1},
	"logs":    {"--tail": 1, "-f": 0, "--follow": 0, "--no-log-prefix": 0, "--no-color": 0, "--since": 1, "-t": 0},
	"port":    {},
	"ps":      {"-a": 0, "--all": 0, "-q": 0, "--quiet": 0, "--services": 0, "--format": 1, "--status": 1, "--filter": 1},
	"pull":    {"-q": 0, "--quiet": 0, "--ignore-buildable": 0, "--ignore-pull-failures": 0, "--include-deps": 0},
	"restart": {"-t": 1, "--timeout": 1, "--no-deps": 0},
	"rm":      {"-f": 0, "-s": 0, "-v": 0, "-fs": 0, "-fsv": 0},
	"run":     {"--rm": 0, "-T": 0, "--no-deps": 0, "-e": 1, "--env": 1, "--quiet-pull": 0, "-w": 1, "--workdir": 1, "--entrypoint": 1},
	"start":   {},
	"stop":    {"-t": 1, "--timeout": 1},
	"top":     {},
	"up": {"-d": 0, "--detach": 0, "--no-build": 0, "--pull": 1, "--force-recreate": 0, "--wait": 0, "--remove-orphans": 0,
		"--no-start": 0, "--no-deps": 0, "--quiet-pull": 0, "--no-recreate": 0, "--wait-timeout": 1},
}

// ReadVerbs are the verbs of Verbs that only read: the door writes no line for them.
var ReadVerbs = []string{"images", "logs", "port", "ps", "top"}

// CheckVerb checks a compose command: its verb, and every flag up to where its
// arguments stop being compose's. Compose takes a flag after a service too, so
// only what follows exec's and run's service is not compose's.
func (p Policy) CheckVerb(argv []string) error {
	if len(argv) == 0 {
		return refuse("no compose command")
	}
	verb, rest := argv[0], argv[1:]
	known, ok := Verbs[verb]
	if !ok {
		return refuse("not a request: %s", verb)
	}
	named := map[string]bool{}
	// Every value handed over is of a variable the command names alone.
	unnamed := func() error {
		for _, k := range slices.Sorted(maps.Keys(p.EnvValues)) {
			if !named[k] {
				return refuse("%s: a value of no variable it names: %s", verb, k)
			}
		}
		return nil
	}
	for i := 0; i < len(rest); {
		arg := rest[i]
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			if verb == "exec" || verb == "run" {
				return unnamed()
			}
			i++
			continue
		}
		name, value, hasValue := strings.Cut(arg, "=")
		takes, ok := known[name]
		if !ok {
			return refuse("%s: flag %s", verb, arg)
		}
		if takes == 0 && hasValue {
			return refuse("%s: flag %s", verb, arg)
		}
		next := i + 1
		if takes == 1 && !hasValue {
			if next >= len(rest) {
				return refuse("%s: flag %s takes a value", verb, arg)
			}
			value = rest[next]
			next++
		}
		// A start runs the image the door claimed, never one compose pulls then: missing
		// would override the file's pull_policy never.
		if name == "--pull" && takes == 1 && value != "never" {
			return refuse("%s: --pull takes only never: pull first, then start", verb)
		}
		// `--rmi all` would take images other projects run.
		if name == "--rmi" && value != "local" {
			return refuse("%s: --rmi takes only local", verb)
		}
		// A variable named alone resolves in the file of its values (EnvValues), never in the
		// door's own environment.
		if (name == "-e" || name == "--env") && !strings.Contains(value, "=") {
			if _, ok := p.EnvValues[value]; !ok {
				return refuse("%s: %s %s: a variable without its value", verb, name, value)
			}
			named[value] = true
		}
		// A shell's user (devopsy.shell.user) is held as a service's `user:` is.
		if name == "-u" || name == "--user" {
			if why := p.userRefused(value, p.UIDs); why != "" {
				return refuse("%s: user %s", verb, why)
			}
		}
		i = next
	}
	return unnamed()
}

// operands are the words of a checked argv that are no flag of its verb's nor a flag's value,
// as CheckVerb reads them: a restart's or a start's services, for instance.
func operands(argv []string) []string {
	if len(argv) == 0 {
		return nil
	}
	known := Verbs[argv[0]]
	var words []string
	for i := 1; i < len(argv); i++ {
		arg := argv[i]
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			words = append(words, arg)
			continue
		}
		if name, _, hasValue := strings.Cut(arg, "="); known[name] == 1 && !hasValue {
			i++
		}
	}
	return words
}

// ComposeWords are what a checked compose argv says, as CheckVerb reads it, for the door's line:
// its flags by the names Verbs has them under, each once, never a value; and the operands that
// name a service of the checked file (service), the first for exec and run, whose words past it
// are the command's, all of them for the other verbs.
func ComposeWords(argv []string, service func(string) bool) (flags, services []string) {
	if len(argv) == 0 {
		return nil, nil
	}
	verb, known := argv[0], Verbs[argv[0]]
	one := verb == "exec" || verb == "run"
	for i := 1; i < len(argv); i++ {
		arg := argv[i]
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			if service(arg) && !slices.Contains(services, arg) {
				services = append(services, arg)
			}
			if one {
				break
			}
			continue
		}
		name, _, hasValue := strings.Cut(arg, "=")
		takes, ok := known[name]
		if !ok {
			continue
		}
		if !slices.Contains(flags, name) {
			flags = append(flags, name)
		}
		if takes == 1 && !hasValue {
			i++
		}
	}
	return flags, services
}
