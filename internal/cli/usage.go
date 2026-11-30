package cli

import (
	"slices"
	"strings"

	"github.com/hanoii/devopsy-cli/internal/report"
)

// UsageCode is devopsy's exit for a command line it cannot run as typed (a flag given a word
// it does not take or missing one, a flag or a word it does not know), before anything runs:
// 1 is a command that ran and failed.
const UsageCode = 2

// UsageError is a command line devopsy cannot run as typed: its message names the word, its
// detail is the flag's usage (FlagUsage), and it exits UsageCode (Err).
type UsageError struct {
	// Flag is the flag, then what of it was typed before the wrong word (--project-users
	// add): its first word finds the usage, a later one that is a subcommand narrows it.
	Flag string
	// Word is the word Flag does not take; with none, Needs is what it needs and was not
	// given (<service>).
	Word, Needs string
	// Address is the address as typed, which the usage names, and Server the one its forms
	// for a server name (@<server>): "" for none.
	Address, Server string
	// Usage is the usage of a flag that has none in its help or Flags (a hidden flag's):
	// what follows devopsy.
	Usage string
	// Details say why the word is wrong where the usage does not; Remedies what to run.
	Details  []string
	Remedies []report.Remedy
}

// Err is u as the error a command returns: an ExitError of UsageCode around its Failure.
func (u UsageError) Err() error {
	msg := u.Flag + " takes no " + u.Word
	if u.Word == "" {
		msg = u.Flag + " needs " + u.Needs
	}
	flag, sub, _ := strings.Cut(u.Flag, " ")
	sub, _, _ = strings.Cut(sub, " ")
	var details []string
	for _, f := range FlagUsage(flag, sub, u.Address, u.Server) {
		details = append(details, "usage: "+f)
	}
	if len(details) == 0 && u.Usage != "" {
		details = []string{"usage: devopsy " + u.Usage}
	}
	return &ExitError{Code: UsageCode, Err: &report.Failure{Msg: msg, Details: append(details, u.Details...), Remedies: u.Remedies}}
}

// usageForm is one way to type a flag, as its help's Usage gives it: the address it takes
// (@<target>, [@<server>]..., "" for none), the flag, and what follows it.
type usageForm struct{ addr, flag, rest string }

// usageForms are the forms of the usage that opens help (Usage: devopsy ..., each further
// form on a line of its own, a long one wrapped onto lines that do not start with devopsy).
func usageForms(help string) []usageForm {
	para, _, _ := strings.Cut(help, "\n\n")
	var lines []string
	for _, l := range strings.Split(strings.TrimPrefix(para, "Usage:"), "\n") {
		l = strings.TrimSpace(l)
		if strings.HasPrefix(l, "devopsy ") || len(lines) == 0 {
			lines = append(lines, l)
		} else {
			lines[len(lines)-1] += " " + l
		}
	}
	var forms []usageForm
	for _, l := range lines {
		words := strings.Fields(strings.TrimPrefix(l, "devopsy "))
		var f usageForm
		if len(words) > 0 && (strings.HasPrefix(words[0], "@<") || strings.HasPrefix(words[0], "[@<")) {
			f.addr, words = words[0], words[1:]
		}
		if len(words) == 0 {
			continue
		}
		f.flag, f.rest = words[0], strings.Join(words[1:], " ")
		forms = append(forms, f)
	}
	return forms
}

// flagForms are flag's forms: its help's (RemoteCommandHelp), else its rows' in Flags.
func flagForms(flag string) []usageForm {
	if h, ok := RemoteCommandHelp[flag]; ok {
		return usageForms(h)
	}
	var forms []usageForm
	for _, g := range Flags {
		for _, f := range g.Flags {
			if f.Name == flag {
				addr := strings.NewReplacer("t", "<target>", "s", "<server>").Replace(f.Scope.prefix())
				forms = append(forms, usageForm{addr, f.Name, f.Args})
			}
		}
	}
	return forms
}

// FlagUsage is how to type flag, a line for each form, as its help or its row in Flags says:
// the forms of flag itself (--vars-instance, not the --vars its help opens with); with an
// address, those that take one, it in their place; without one, those that need none; with
// sub, a word that follows the flag, the forms it starts, when it starts any. A form whose
// words are [...] takes those of the help's first form, as its help means.
func FlagUsage(flag, sub, address, server string) []string {
	all := flagForms(flag)
	forms := keepForms(all, func(f usageForm) bool { return f.flag == flag })
	// The address for a form's placeholder.
	addressOf := func(f usageForm) string {
		if strings.Contains(f.addr, "<server>") {
			return server
		}
		return address
	}
	forms = keepForms(forms, func(f usageForm) bool {
		if addressOf(f) != "" {
			return f.addr != ""
		}
		return f.addr == "" || strings.HasPrefix(f.addr, "[")
	})
	if sub != "" {
		forms = keepForms(forms, func(f usageForm) bool { return f.rest == sub || strings.HasPrefix(f.rest, sub+" ") })
	}
	var out []string
	for _, f := range forms {
		if f.rest == "[...]" && len(all) > 0 {
			f.rest = all[0].rest
		}
		line := "devopsy "
		switch {
		case addressOf(f) != "" && f.addr != "":
			line += "@" + addressOf(f) + " "
		case f.addr != "" && !strings.HasPrefix(f.addr, "["):
			line += f.addr + " "
		}
		if line = strings.TrimSpace(line + f.flag + " " + f.rest); !slices.Contains(out, line) {
			out = append(out, line)
		}
	}
	return out
}

// HelpAsked reports whether args, a flag and the words after it, ask for the flag's help
// (RemoteCommandHelp): --help or -h right after the flag, or after any of its later words
// when they are all devopsy's own, up to a --. A flag that hands its later words to another
// program (Flag.Passes: --shell's command) takes it right after itself only: further on, it is
// that program's.
func HelpAsked(args []string) bool {
	if len(args) < 2 {
		return false
	}
	if _, ok := RemoteCommandHelp[args[0]]; !ok {
		return false
	}
	words := args[1:]
	// Past --, every word is another program's.
	if i := slices.Index(words, "--"); i >= 0 {
		words = words[:i]
	}
	if slices.ContainsFunc(flagsWhere(func(Scope) bool { return true }), func(f Flag) bool { return f.Name == args[0] && f.Passes }) {
		words = words[:1]
	}
	return slices.ContainsFunc(words, func(w string) bool { return w == "--help" || w == "-h" })
}

// keepForms are the forms ok keeps, or all of them when it keeps none: a usage is never
// empty for a filter that fits no form.
func keepForms(forms []usageForm, ok func(usageForm) bool) []usageForm {
	kept := slices.DeleteFunc(slices.Clone(forms), func(f usageForm) bool { return !ok(f) })
	if len(kept) == 0 {
		return forms
	}
	return kept
}

// WordsError is the usage error of flag given args, where it takes the words names: the first
// word it does not take, else those missing. A name in <> is any word but a flag, one in [] a word that may
// be left out, a|b either, and one ending in ... takes any more; the others are words to type,
// which the error names after the flag; when they all fit, the caller found one wrong, and it is
// the last. names are the usage of a flag that has none of its own (a hidden flag's: UsageError.Usage).
func WordsError(flag string, args []string, names ...string) UsageError {
	u := UsageError{Flag: flag, Usage: strings.Join(append([]string{flag}, names...), " ")}
	for i, n := range names {
		optional := strings.HasPrefix(n, "[")
		if i >= len(args) {
			for _, rest := range names[i:] {
				if !strings.HasPrefix(rest, "[") {
					u.Needs = strings.TrimSpace(u.Needs + " " + rest)
				}
			}
			return u
		}
		if strings.HasSuffix(n, "...") {
			// It takes the rest: the first that is a flag, else, the caller having found
			// one wrong, the last.
			rest := args[i:]
			u.Word = rest[len(rest)-1]
			if j := slices.IndexFunc(rest, func(a string) bool { return strings.HasPrefix(a, "-") }); j >= 0 {
				u.Word = rest[j]
			}
			return u
		}
		word := strings.Trim(n, "[]")
		if strings.HasPrefix(word, "<") && !strings.HasPrefix(args[i], "-") {
			continue
		}
		if !slices.Contains(strings.Split(word, "|"), args[i]) {
			u.Word = args[i]
			return u
		}
		if !optional {
			u.Flag += " " + args[i]
		}
	}
	switch {
	case len(args) > len(names):
		u.Word = args[len(names)]
	case len(args) > 0:
		// The words fit, and the caller found one wrong: the last.
		u.Word = args[len(args)-1]
	}
	return u
}
