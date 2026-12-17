package cli

import (
	"slices"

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
	// Verb is a compose word's, as typed (ReadCompose); Operands its words past its flags and
	// their values, as typed (for exec and run the service alone); Redirected compose's own
	// flags before it that point it at another project or other files (RedirectFlags), by name.
	Verb       string
	Operands   []string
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

// RedirectFlags are compose's global flags that point it at another project or other files: a
// line of words run with them names no service of the release's. Compose takes them before its
// verb alone (ReadCompose).
var RedirectFlags = []string{"-p", "--project-name", "-f", "--file", "--project-directory", "--workdir", "--env-file"}

// ReadOnlyVerbs are compose's words that only read: no line is written for them. wait is one
// but with --down-project, which takes the project down (composeDid).
var ReadOnlyVerbs = []string{"ps", "logs", "top", "images", "ls", "port", "version", "help", "events", "stats", "volumes", "wait"}

// composeDid is what compose's command line args runs (Did), as compose reads it (ReadCompose):
// its verb, its words past its flags, and the flags before it that point it elsewhere, by name.
// config and convert are a read, which --dry-run does not change; otherwise nil for --dry-run,
// which runs nothing, and for a word that only reads.
func composeDid(args []string) *Did {
	c := ReadCompose(args)
	switch {
	case c.Verb == "config" || c.Verb == "convert":
		return &Did{Kind: activity.KindRead, What: activity.ReadConfig, Shown: configShown(c)}
	case c.DryRun:
		return nil
	case c.Verb == "wait" && slices.ContainsFunc(c.Flags, func(f ComposeFlag) bool { return f.Name == "--down-project" && f.On }):
	case slices.Contains(ReadOnlyVerbs, c.Verb):
		return nil
	}
	d := &Did{Kind: activity.KindCompose, Verb: c.Verb, Redirected: c.Redirected}
	for _, i := range c.Operands {
		d.Operands = append(d.Operands, args[i])
	}
	return d
}

// configListing are config's flags that print names, a hash or nothing, never a value.
var configListing = []string{"--services", "--volumes", "--networks", "--images", "--profiles", "--models", "--hash", "-q", "--quiet"}

// configShown says whether compose's config, read in c, prints the values it resolved: not when
// it only lists names or validates, by a listing flag that is on.
func configShown(c ComposeArgs) bool {
	return !slices.ContainsFunc(c.Flags, func(f ComposeFlag) bool { return f.On && slices.Contains(configListing, f.Name) })
}
