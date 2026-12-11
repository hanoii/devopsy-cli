package report

import (
	"slices"
	"strings"
)

// Placeholder is a value devopsy cannot know where a command it offers needs it (no address
// known, a file only its reader names): Word, one lowercase word in braces, stands for it in
// the command, and Named says what goes in its place. Braces because a placeholder copied
// unchanged then reaches devopsy as typed in every shell (an angle bracket is a redirection, a
// square one a glob), and no name devopsy takes holds one: devopsy refuses an address holding
// a brace, naming the placeholder (PlaceholderIn).
type Placeholder struct {
	Word, Named string
	// address is how it stands after @ in place of an address, Word when "" (a server's
	// placeholder takes the colon a server named alone takes).
	address string
}

// The placeholders a command devopsy offers may hold, each only for a value devopsy cannot
// know.
var (
	EnvironmentPlaceholder = Placeholder{Word: "{environment}", Named: "the environment's address"}
	ServerPlaceholder      = Placeholder{Word: "{server}", Named: "the server's address", address: "{server}:"}
	DeployUserPlaceholder  = Placeholder{Word: "{deploy-user}", Named: "the deploy user's login"}
	HostPlaceholder        = Placeholder{Word: "{host}", Named: "the server's host"}
	// The rest are values only the reader names, never an address.
	ProjectPlaceholder       = Placeholder{Word: "{project}", Named: "the project's name"}
	PublicKeyFilePlaceholder = Placeholder{Word: "{public-key-file}", Named: "the public key file"}
	ServicePlaceholder       = Placeholder{Word: "{service}", Named: "the service's name"}
	CommandPlaceholder       = Placeholder{Word: "{command}", Named: "the command"}
	TimeServerPlaceholder    = Placeholder{Word: "{time-server}", Named: "a time server's host"}
)

// Placeholders are all of them, for PlaceholderIn and Naming.
var Placeholders = []Placeholder{EnvironmentPlaceholder, ServerPlaceholder, DeployUserPlaceholder, HostPlaceholder, ProjectPlaceholder, PublicKeyFilePlaceholder, ServicePlaceholder, CommandPlaceholder, TimeServerPlaceholder}

// InPlace says what goes in p's place, for a text that names it.
func (p Placeholder) InPlace() string { return p.Named + " in place of " + p.Word }

// Or is address, the one known, else p as it stands in its place after @, with the
// placeholders that puts there (p, or none).
func (p Placeholder) Or(address string) (string, []Placeholder) {
	if address != "" {
		return address, nil
	}
	if p.address != "" {
		return p.address, []Placeholder{p}
	}
	return p.Word, []Placeholder{p}
}

// PlaceholderIn is the first of Placeholders s holds, false for none: for refusing what a
// reader copied unchanged, never for telling what a command devopsy offers holds (Offered).
func PlaceholderIn(s string) (Placeholder, bool) {
	for _, p := range Placeholders {
		if strings.Contains(s, p.Word) {
			return p, true
		}
	}
	return Placeholder{}, false
}

// PlaceholdersOf are the placeholders of words, each a placeholder's Word (a command's holds
// carried as words, in a setup's refusal), a word that is none left out.
func PlaceholdersOf(words []string) []Placeholder {
	var ps []Placeholder
	for _, p := range Placeholders {
		if slices.Contains(words, p.Word) {
			ps = append(ps, p)
		}
	}
	return ps
}

// Words are c's placeholders by their words, for carrying them where a Placeholder cannot go
// (PlaceholdersOf).
func (c Offered) Words() []string {
	var words []string
	for _, p := range c.Holds {
		words = append(words, p.Word)
	}
	return words
}

// Offered is a command devopsy offers, Line as it is copied, Holds the placeholders its site put
// in it: never read from Line, where a word of the operator's (a command carried to run again,
// a path) may look like one.
type Offered struct {
	Line  string
	Holds []Placeholder
}

// Cmd is line, holding holds, the placeholders its site put in it (none for a command whose
// every word devopsy knows or the operator typed).
func Cmd(line string, holds ...Placeholder) Offered { return Offered{line, holds} }

// Holding is c also holding holds, the placeholders its site put in its words.
func (c Offered) Holding(holds ...Placeholder) Offered {
	c.Holds = append(slices.Clip(c.Holds), holds...)
	return c
}

// Devopsy is the command devopsy @<address> args, p in the address's place when address is ""
// (Placeholder.Or): the form of every devopsy command offered at an address.
func Devopsy(address string, p Placeholder, args string) Offered {
	at, holds := p.Or(address)
	return Cmd("devopsy @"+at+" "+args, holds...)
}

// Naming is text naming what goes in the place of each of holds (the placeholders a command or a
// line that text shows holds), text as it is with none: a text ending with a colon keeps it
// after the names, and an empty one is the names alone.
func Naming(text string, holds ...Placeholder) string {
	var named []string
	for _, p := range Placeholders {
		if slices.Contains(holds, p) {
			named = append(named, p.InPlace())
		}
	}
	if len(named) == 0 {
		return text
	}
	with := "with " + strings.Join(named, " and ")
	t, colon := strings.CutSuffix(text, ":")
	if t != "" {
		with = t + ", " + with
	}
	if colon || text == "" {
		with += ":"
	}
	return with
}

// Offer is kind (Fix or Hint) offering cmds under text, the one way a command devopsy offers
// says it: the placeholders the commands hold are named in text (Naming), so a command is
// offered whether or not devopsy knows every value it takes.
func Offer(kind func(string, ...string) Remedy, text string, cmds ...Offered) Remedy {
	var holds []Placeholder
	lines := make([]string, len(cmds))
	for i, c := range cmds {
		lines[i] = c.Line
		holds = append(holds, c.Holds...)
	}
	return kind(Naming(text, holds...), lines...)
}
