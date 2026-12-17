package cli

import (
	"slices"
	"strings"

	"github.com/hanoii/devopsy-cli/internal/activity"
)

// Did is what a Plan runs, as the server's activity log names it (internals/activity.md, "What
// devopsy runs"): the kind of its exec line, and what Build knows of it where it already knows,
// with no file read for it. main writes the line, filtering the words against the release's
// services, only where one is written.
type Did struct {
	// Kind is the line's (activity.KindCompose, KindCommand, KindCapability, KindShell, or
	// KindRead for compose's config and the env capability).
	Kind string
	// Verb is a compose word's, as typed (composeCommand); Words what follows it, as typed;
	// Redirected compose's own flags before it that point it at another project or other
	// files (RedirectFlags), by name.
	Verb       string
	Words      []string
	Redirected []string
	// Command is a project command's name, or a capability's name and action.
	Command string
	// Service is --shell's, "" through the project's shell capability; Interactive a --shell
	// with no command.
	Service     string
	Interactive bool
	// What and Shown are a read's (activity.ReadConfig, ReadCapability, ReadEnv).
	What  string
	Shown bool
}

// RedirectFlags are compose's own flags that point it at another project or other files: a
// line of words run with them names no service of the release's.
var RedirectFlags = []string{"-p", "--project-name", "-f", "--file", "--project-directory", "--env-file"}

// ComposeOwnShortFlags are the verbs that take a short flag of compose's own for themselves (by
// compose's --help): after any other verb compose takes -f and -p as its global ones, with a
// value.
var ComposeOwnShortFlags = map[string][]string{
	"rm":      {"-f"},
	"logs":    {"-f"},
	"version": {"-f"},
	"run":     {"-p"},
	"commit":  {"-p"},
}

// ReadOnlyVerbs are compose's words that only read: no line is written for them.
var ReadOnlyVerbs = []string{"ps", "logs", "top", "images", "ls", "port", "version", "help", "events", "stats", "volumes", "wait"}

// composeDid is what compose's command line args runs (Did): its verb past compose's global
// flags, the words after it, and the redirecting flags before it, by name; nil for --dry-run,
// which runs nothing, and for a word that only reads. config and convert are a read.
func composeDid(args []string) *Did {
	if dryRun(args) {
		return nil
	}
	d := &Did{Kind: activity.KindCompose}
	for i := 0; i < len(args); i++ {
		a := args[i]
		name, _, inline := strings.Cut(a, "=")
		switch {
		case slices.Contains(ComposeGlobalValueFlags, name):
			if slices.Contains(RedirectFlags, name) && !slices.Contains(d.Redirected, name) {
				d.Redirected = append(d.Redirected, name)
			}
			if !inline {
				i++
			}
		case strings.HasPrefix(a, "-"):
		default:
			d.Verb, d.Words = a, slices.Clone(args[i+1:])
			i = len(args)
		}
	}
	switch {
	case slices.Contains(ReadOnlyVerbs, d.Verb):
		return nil
	case d.Verb == "config" || d.Verb == "convert":
		return &Did{Kind: activity.KindRead, What: activity.ReadConfig, Shown: true}
	}
	return d
}
