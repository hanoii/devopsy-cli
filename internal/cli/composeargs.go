package cli

import (
	"slices"
	"strconv"
	"strings"
)

// ComposeArgs is compose's command line (what follows `docker compose`) as compose reads it,
// the one reading of it (ReadCompose): the verb, compose's own flags before it and after it,
// and the verb's other words.
type ComposeArgs struct {
	// Verb is compose's command, "" without one; At its index, -1 without one.
	Verb string
	At   int
	// Redirected are the flags before the verb that point compose at another project or other
	// files (RedirectFlags), by name, each once.
	Redirected []string
	// DryRun is --dry-run as compose takes it, the last one saying (dryRun).
	DryRun bool
	// Help is -h or --help among compose's own flags, never as a flag's value.
	Help bool
	// Flags are compose's own flags after the verb, in order, up to `--` and, for exec and run,
	// up to the service.
	Flags []ComposeFlag
	// Operands are the indexes of the verb's other words, a flag's value never among them: for
	// exec and run the service alone, what follows it being the service's command.
	Operands []int
}

// ComposeFlag is one of compose's own flags after the verb: its index, its name (`-e` for
// `-eFOO`, `--env` for `--env=FOO`), whether it takes the next word as its value (Next), and
// its value as a bool's (On), false only when written off (`--quiet=false`, `-q=false`).
type ComposeFlag struct {
	At   int
	Name string
	Next bool
	On   bool
}

// composeHiddenGlobalValueFlags are compose's global flags that take a value and are hidden from
// its help (compose 5.5.0): --workdir, the old name of --project-directory, and
// --insecure-registry.
var composeHiddenGlobalValueFlags = []string{"--workdir", "--insecure-registry"}

// serviceFirstVerbs are compose's words whose flags stop at their service, everything after it
// being the service's command (compose 5.5.0 reads `exec app tool --dry-run` as the tool's).
var serviceFirstVerbs = []string{"exec", "run"}

// ReadCompose reads compose's command line args as compose 5.5.0 does: before the verb its
// global flags alone (ComposeGlobalValueFlags and the hidden ones, a short one's value attached
// or next, a long one's after = or next); after it the verb's own flags (ComposeValueFlags,
// short ones in a cluster, `-Te FOO` being -T and -e FOO), -h, --help and --dry-run, compose
// taking no other global flag there; `--` ending the flags; exec's and run's at the service.
func ReadCompose(args []string) ComposeArgs {
	c := ComposeArgs{At: -1}
	globals := slices.Concat(ComposeGlobalValueFlags, composeHiddenGlobalValueFlags)
	for i := 0; i < len(args); i++ {
		a := args[i]
		if c.At < 0 {
			if !strings.HasPrefix(a, "-") || a == "-" {
				c.Verb, c.At = a, i
				continue
			}
			if a == "--" {
				// compose takes no verb after it: what follows is no command of its own.
				return c
			}
			name, next, _ := c.flag(a, globals)
			if slices.Contains(RedirectFlags, name) && !slices.Contains(c.Redirected, name) {
				c.Redirected = append(c.Redirected, name)
			}
			if next {
				i++
			}
			continue
		}
		first := slices.Contains(serviceFirstVerbs, c.Verb)
		if a == "--" {
			// Every word after it is an operand; exec's and run's first is the service.
			for j := i + 1; j < len(args); j++ {
				c.Operands = append(c.Operands, j)
				if first {
					break
				}
			}
			return c
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			c.Operands = append(c.Operands, i)
			if first {
				return c
			}
			continue
		}
		name, next, on := c.flag(a, ComposeValueFlags[c.Verb])
		c.Flags = append(c.Flags, ComposeFlag{At: i, Name: name, Next: next && i+1 < len(args), On: on})
		if next {
			i++
		}
	}
	return c
}

// flag reads the flag word a, valued its flags that take a value: its name, whether its value
// is the next word, and its value as a bool's (boolValue). -h, --help and --dry-run are noted on
// c.
func (c *ComposeArgs) flag(a string, valued []string) (name string, next, on bool) {
	if strings.HasPrefix(a, "--") {
		name, value, inline := strings.Cut(a, "=")
		on = !inline || boolValue(value)
		switch {
		case name == "--help" && !inline:
			c.Help = true
		case name == "--dry-run":
			c.DryRun = on
		}
		return name, !inline && slices.Contains(valued, name), on
	}
	// A cluster of short flags, as pflag reads it: each a letter, until one followed by =, whose
	// value is what follows the =, or one that takes a value, whose value is the rest of the
	// word, else the next word. Either ends the cluster, and is the flag's name.
	for j := 1; j < len(a); j++ {
		short := "-" + a[j:j+1]
		if name == "" {
			name = short
		}
		if j+1 < len(a) && a[j+1] == '=' {
			return short, false, boolValue(a[j+2:])
		}
		if short == "-h" && len(a) == 2 {
			c.Help = true
		}
		if slices.Contains(valued, short) {
			return short, j+1 == len(a), true
		}
	}
	return name, false, true
}

// boolValue is a bool flag's written value as compose takes it, true for what does not parse
// (compose refuses it, and nothing then runs).
func boolValue(v string) bool {
	b, err := strconv.ParseBool(v)
	return err != nil || b
}
