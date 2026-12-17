package remote

import (
	"cmp"
	"fmt"
	"math/rand/v2"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/hanoii/devopsy-cli/internal/report"
)

// What every session carries for the hints a devopsy on the server says (Call.Run):
// devopsy talking to devopsy, internal, and only ever a hint's command, never a decision.
const (
	// CommandEnv is the operator's command as typed (Command), the same through every session
	// of one operation: what a hint to run it again offers.
	CommandEnv = "DEVOPSY_INTERNAL_COMMAND"
	// AddressEnv is the address of the target the session is on, as the operator would type
	// it (TypedAddress): what a hint of another command on that environment names.
	AddressEnv = "DEVOPSY_INTERNAL_ADDRESS"
	// HintAddressEnv is that address as a hint to release, roll back, sync or restore names
	// it (HintAddress).
	HintAddressEnv = "DEVOPSY_INTERNAL_HINT_ADDRESS"
	// EnvironmentEnv is the compose name of the environment those addresses name
	// (Target.ComposeName): what a devopsy in a release compares with its own (Session.In).
	EnvironmentEnv = "DEVOPSY_INTERNAL_ENVIRONMENT"
	// ServerEnv is the address of the target the session is on as typed, a server named alone
	// included (TypedAddress): what a hint of a server's command (cli.ServerScope) names.
	ServerEnv = "DEVOPSY_INTERNAL_SERVER"
	// HostEnv is the server the session reached, as its SSH destination (Target.Host, a login
	// and a port included): what a hint to log in as another user names (AsUser).
	HostEnv = "DEVOPSY_INTERNAL_HOST"
)

// What every session carries for the server's activity log (internal/activity): the
// invocation's id, and who claims to run it, never a decision.
const (
	// OpEnv is the invocation's id (Op), the same through every session of one operation.
	OpEnv = "DEVOPSY_INTERNAL_OP"
	// ByEnv is the operator (Whoami), RunEnv the CI run's URL (RunURLEnv).
	ByEnv  = "DEVOPSY_INTERNAL_BY"
	RunEnv = "DEVOPSY_INTERNAL_RUN"
	// RunURLEnv is the CI run's URL in the operator's process environment (devopsy-action
	// sets it), never a project's .env: what a server's lines name as run.
	RunURLEnv = "DEVOPSY_RUN_URL"
	// CommandTargetEnv carries a `## Needs:` command's address to the devopsy that runs it
	// (internal/cli), which gives the command no session's id or claims.
	CommandTargetEnv = "DEVOPSY_INTERNAL_COMMAND_TARGET"
	// NestedEnv set says a devopsy runs under another (a script's call, a step, a hook, a
	// project command, a capability): it writes no line for what it execs or reads
	// (internals/activity.md, "The nested marker"). Every devopsy sets it for what it starts, a
	// script per call (headDevopsy, devopsyCommand), and every session's head unsets it, so a
	// command typed at a target or in a host shell is first level there.
	NestedEnv = "DEVOPSY_INTERNAL_NESTED"
)

// Op is this devopsy's invocation id (NewOp), set by main: what its sessions carry as OpEnv,
// each devopsy that opens a session making its own.
var Op string

// NewOp is a new invocation id, a sync's id's form (SyncIDPattern): the time, then random hex,
// so two never share one, from one operator or two.
func NewOp() string {
	return fmt.Sprintf("%d.%06x", time.Now().Unix(), rand.IntN(1<<24))
}

// byMax and runMax cap who runs an operation and its CI run's URL, as carried.
const (
	byMax  = 256
	runMax = 300
)

// claimedBy says whether b is a who a session carries: within its cap, on one line.
func claimedBy(b string) bool { return b != "" && len(b) <= byMax && !hasControl(b) }

// claimedRun says whether u is a CI run's URL a session carries: https, within its cap, one
// word.
func claimedRun(u string) bool {
	return strings.HasPrefix(u, "https://") && len(u) <= runMax && !hasControl(u) && !strings.ContainsAny(u, " \t")
}

// Claims are who runs this devopsy's operation and its CI run, as its sessions carry them: the
// session's own where this devopsy runs in one, else the operator's (Whoami, RunURLEnv).
func Claims(getenv func(string) string) (by, run string) {
	s := SessionFrom(getenv)
	by, run = s.By, s.Run
	if by == "" && s.Op == "" {
		if w := Whoami(); claimedBy(w) {
			by = w
		}
	}
	if run == "" && s.Op == "" {
		if u := getenv(RunURLEnv); claimedRun(u) {
			run = u
		}
	}
	return by, run
}

// commandMax and addressMax cap what a session's values may hold, wherever they are read
// (SessionFrom) or sent: a value is an argument of a hint, and the door's caller sets them.
const (
	commandMax = 2048
	addressMax = 512
)

// Command is the operator's command, exported into every session as CommandEnv: the
// session's own when devopsy runs in one (a server's devopsy passes it on unchanged), else
// this devopsy's arguments as typed (OperatorCommand). Set by main.
var Command string

// OperatorCommand is the command a session carries: the one the session this devopsy runs
// in carries (getenv's CommandEnv, checked as SessionFrom does), else args, this devopsy's
// own after its name, as one command to copy (CommandOf); none when no session carries it
// (carried).
func OperatorCommand(getenv func(string) string, args []string) string {
	if c := SessionFrom(getenv).Command; c != "" {
		return c
	}
	if c := CommandOf(args); carried(c) {
		return c
	}
	return ""
}

// carried says whether c is a command a session carries: devopsy's, within its cap, and on
// one line with no control character (an argument of several lines), since a hint offers it
// as one line to copy.
func carried(c string) bool {
	return len(c) <= commandMax && strings.HasPrefix(c, "devopsy ") && !hasControl(c)
}

// Session is what a devopsy on a server knows of the session it runs in, for its hints
// alone: the operator's command, and the address of the session's environment as typed and
// as a release's hint names it, each "" when the session carries none.
type Session struct {
	Command, Address, Hint string
	// Server is the address a server's command takes, a server named alone included.
	Server string
	// Name is the compose name of the environment Address and Hint name.
	Name string
	// Host is the server's SSH destination (HostEnv), a login and a port included.
	Host string
	// Op, By and Run are the invocation's id and what it claims of who runs it (OpEnv, ByEnv,
	// RunEnv), for the activity log.
	Op, By, Run string
}

// SessionFrom reads the session's values from getenv: the command only as Command writes
// it (carried), the addresses only together and only when each parses as
// an environment's address within its cap. A value that does not is dropped, never an
// error: a hint then offers its placeholder (report.Placeholder).
func SessionFrom(getenv func(string) string) Session {
	var s Session
	if c := getenv(CommandEnv); carried(c) {
		s.Command = c
	}
	if a, h := getenv(AddressEnv), getenv(HintAddressEnv); IsAddress(a) && IsAddress(h) {
		s.Address, s.Hint = a, h
		if n := getenv(EnvironmentEnv); len(n) <= addressMax && composeNameRe.MatchString(n) {
			s.Name = n
		}
	}
	if a := getenv(ServerEnv); isServerAddress(a) {
		s.Server = a
	}
	if h := getenv(HostEnv); len(h) <= addressMax {
		if _, _, ok := ParseServer(h); ok {
			s.Host = h
		}
	}
	if op := getenv(OpEnv); SyncIDPattern.MatchString(op) {
		s.Op = op
		if b := getenv(ByEnv); claimedBy(b) {
			s.By = b
		}
		if u := getenv(RunEnv); claimedRun(u) {
			s.Run = u
		}
	}
	return s
}

// AsUser is the server named alone (<server>:, as a server's command takes it) at host, an
// SSH destination (Target.Host, ParseServer's form), logged in as user in place of its login:
// what a hint to ask as the deploy user names. An IPv6 address without a port gets its
// brackets, which the colon after it needs.
func AsUser(host, user string) string {
	host = WithoutUser(host)
	if strings.Count(host, ":") > 1 && !strings.HasPrefix(host, "[") {
		host = "[" + host + "]"
	}
	return user + "@" + host + ":"
}

// WithoutUser is host, an SSH destination (Target.Host, ParseServer's form), without its login:
// the server as ssh's config sees it, its port kept.
func WithoutUser(host string) string {
	if i := strings.LastIndex(host, "@"); i >= 0 {
		return host[i+1:]
	}
	return host
}

// isServerAddress says whether s is an address a server's command takes, within its cap: an
// environment's (IsAddress), or a server named alone (<server>:) that ParseServer takes.
func isServerAddress(s string) bool {
	if IsAddress(s) {
		return true
	}
	server, ok := strings.CutSuffix(s, ":")
	if !ok || len(s) > addressMax {
		return false
	}
	_, _, ok = ParseServer(server)
	return ok
}

// composeNameRe is what a compose name holds (Target.ComposeName).
var composeNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// In is s for a devopsy in the release of the environment whose compose name is name and
// whose DEVOPSY_TARGET is address (ReleaseNames), both "" outside a release. A session
// opened on another environment (a shell that changed directory) names that one, so its
// address is dropped: the directory says which environment a hint names, the session only
// how the operator typed it. Without an address, the release's own, in both forms, taken
// only as IsAddress takes it.
func (s Session) In(name, address string) Session {
	if name != "" && s.Name != name {
		s.Address, s.Hint = "", ""
	}
	if s.Address == "" && IsAddress(address) {
		s.Address, s.Hint = address, address
	}
	return s
}

// SessionIn is the session a devopsy runs in, read from getenv, for a hint about the
// environment whose release the project at projectDir (its .devopsy/) is in (SessionFrom,
// In, ReleaseNames): the one reading of a session for a hint. getenv is the caller's
// environment, the session's own, never one a project's or a server's files loaded into: a
// file setting a session's variable would put its own address in a command offered.
func SessionIn(projectDir string, getenv func(string) string) Session {
	return SessionFrom(getenv).In(ReleaseNames(projectDir))
}

// ReleaseNames is, for the project at projectDir (its .devopsy/), its release's compose name
// and address (ReleasePlaceOf); both "" when it is no release.
func ReleaseNames(projectDir string) (name, address string) {
	place, _, err := ReleasePlaceOf(projectDir)
	if err != nil {
		return "", ""
	}
	return place.ComposeName, place.Address
}

// On is the command devopsy @<Address> args, the environment's placeholder in its place
// without one (report.EnvironmentPlaceholder).
func (s Session) On(args string) report.Offered {
	return report.Devopsy(s.Address, report.EnvironmentPlaceholder, args)
}

// Again is the operator's command the session carries (Command), offered as typed, else c:
// every word of the operator's is theirs, none a placeholder.
func (s Session) Again(c report.Offered) report.Offered {
	if s.Command != "" {
		return report.Cmd(s.Command)
	}
	return c
}

// ServerCommand is the server's command devopsy @<server> args, server the address a server's
// command takes (Session.Server, a server as typed), the server's placeholder in its place
// without one (report.ServerPlaceholder): the one way a server's command is offered.
func ServerCommand(server, args string) report.Offered {
	return report.Devopsy(server, report.ServerPlaceholder, args)
}

// Releasing is On by the address a hint to release, roll back, sync or restore names
// (Hint), the environment's placeholder in its place without one.
func (s Session) Releasing(args string) report.Offered {
	return report.Devopsy(s.Hint, report.EnvironmentPlaceholder, args)
}

// IsAddress says whether s is an environment's address, as typed after @, within its cap:
// an alias, or [<server>:][<instance>/]<environment> with a server ParseServer takes.
func IsAddress(s string) bool {
	if s == "" || len(s) > addressMax {
		return false
	}
	a, err := parseAddress(s)
	if err != nil {
		return false
	}
	if a.server != "" {
		if _, _, ok := ParseServer(a.server); !ok {
			return false
		}
	}
	return true
}

// OwnCommand is this devopsy's own command, args as typed (CommandOf), never a session's
// outer one: what a fix to run it again with another word offers; "" when it is no command a
// line carries (carried).
func OwnCommand(args []string) string {
	if c := CommandOf(args); carried(c) {
		return c
	}
	return ""
}

// CommandOf is devopsy's arguments as one command to copy: devopsy, then each word as a
// shell reads it back (QuoteWord), so the words come back as they were typed.
func CommandOf(args []string) string {
	words := []string{"devopsy"}
	for _, a := range args {
		words = append(words, QuoteWord(a))
	}
	return strings.Join(words, " ")
}

// TypedAddress names t as the operator typed it, for a hint: the alias, a server named alone
// as <host>:, else the address typed (Typed: @prod with its server from DEVOPSY_SERVER stays
// @prod, which works where it was typed), else the resolved one.
func TypedAddress(t *Target) string {
	switch {
	case t.Alias != "":
		return t.Alias
	case t.Name == "":
		return ServerRef(t)
	}
	return cmp.Or(t.Typed, t.Address, t.Name)
}

// sessionExports is the head of a session's script on t: the nested marker unset (NestedEnv),
// NO_COLOR with noColor (the operator's
// own, for a -t session's terminal on the server), Command,
// t's address as typed for a server's command, and as typed and as a release's hint names it with its compose name,
// unless t is a server named alone, which has no environment to name. Each value is one
// quoted word of the script, whatever it holds.
func sessionExports(t *Target, noColor bool) string {
	// A session is first level on its server, whatever opened it: what is typed there writes.
	s := "unset " + NestedEnv + "\n"
	// The operator's NO_COLOR: a -t session's terminal on the server, where its devopsy and
	// compose color, would color what the operator asked plain.
	if noColor {
		s += "NO_COLOR=1; export NO_COLOR\n"
	}
	if carried(Command) {
		s += CommandEnv + "=" + Quote(Command) + "; export " + CommandEnv + "\n"
	}
	if typed := TypedAddress(t); len(typed) <= addressMax {
		s += ServerEnv + "=" + Quote(typed) + "; export " + ServerEnv + "\n"
	}
	if len(t.Host) <= addressMax {
		s += HostEnv + "=" + Quote(t.Host) + "; export " + HostEnv + "\n"
	}
	if SyncIDPattern.MatchString(Op) {
		s += OpEnv + "=" + Op + "; export " + OpEnv + "\n"
		by, run := Claims(os.Getenv)
		if by != "" {
			s += ByEnv + "=" + Quote(by) + "; export " + ByEnv + "\n"
		}
		if run != "" {
			s += RunEnv + "=" + Quote(run) + "; export " + RunEnv + "\n"
		}
	}
	if t.Name != "" {
		if typed, hint := TypedAddress(t), HintAddress(t); len(typed) <= addressMax && len(hint) <= addressMax {
			s += AddressEnv + "=" + Quote(typed) + " " + HintAddressEnv + "=" + Quote(hint) + " " + EnvironmentEnv + "=" + Quote(t.ComposeName()) +
				"; export " + AddressEnv + " " + HintAddressEnv + " " + EnvironmentEnv + "\n"
		}
	}
	return s
}

// CommandAs is the session's command (Command) with its address logged in as user on the
// session's host (AsUser of Host), the rest of the address and every other word as typed: what
// a hint to run it again as another login offers. "" without the command or the host, and for
// a command whose address names no server (an alias, a server from variables), which a hint
// then says in words.
func (s Session) CommandAs(user string) string {
	if s.Command == "" || s.Host == "" {
		return ""
	}
	// Command's words are QuoteWord's: an address is its word after "@", or, quoted as a shell
	// would read it otherwise (an IPv6 address in brackets), inside its quotes.
	words := strings.Split(s.Command, " ")
	for i, w := range words {
		if q, ok := strings.CutPrefix(w, "'"); ok && strings.HasSuffix(q, "'") && !strings.Contains(q[:len(q)-1], "'") {
			w = q[:len(q)-1]
		}
		addr, ok := strings.CutPrefix(w, "@")
		if i == 0 || !ok {
			continue
		}
		// The last ':' ends the server, as parseAddress reads it: a port or an IPv6
		// address before it is the server's.
		j := strings.LastIndex(addr, ":")
		if j < 0 {
			return ""
		}
		words[i] = QuoteWord("@" + AsUser(s.Host, user) + addr[j+1:])
		return strings.Join(words, " ")
	}
	return ""
}
