// Package activity is a server's activity log: one line per operation's start and end, one
// alone for what has no end devopsy sees, appended by the server's devopsy to one file per
// server (Path), read by --activity. A line is JSON in a fixed key order (Line), built from an
// operation's typed fields and its kind's words in the registry (Kinds), never from raw text.
//
// Rules: internals/activity.md.
package activity

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Dir is the log's directory, root's, which --server-setup makes; Path the log in it, the
// deploy user's and append-only.
const (
	Dir  = "/var/lib/devopsy"
	Path = Dir + "/activity.log"
)

// Phases of a line.
const (
	PhaseStart = "start"
	PhaseEnd   = "end"
	PhaseNote  = "note"
	PhaseExec  = "exec"
)

// Results of an end.
const (
	ResultOK      = "ok"
	ResultFailed  = "failed"
	ResultRefused = "refused"
)

// Line is one line of the log, its keys in this order, the time first. Every field but T,
// Kind, Phase and Msg is left out when empty.
type Line struct {
	// T is the server's clock, UTC, in milliseconds (TimeFormat).
	T string `json:"t"`
	// Op is the invocation's id (OpPattern).
	Op    string `json:"op,omitempty"`
	Kind  string `json:"kind"`
	Phase string `json:"phase"`
	// Result is an end's.
	Result string `json:"result,omitempty"`
	// Env is the environment's directory form, <project>/[<instance>/]<environment>, empty for
	// a server's line.
	Env string `json:"env,omitempty"`
	// Took is an end's milliseconds.
	Took *int64 `json:"took,omitempty"`
	// V is the server's devopsy; Was the one before it, on an upgrade's line.
	V   string `json:"v,omitempty"`
	Was string `json:"was,omitempty"`
	// Changed are what an operation changed, by name, the first MaxList (Count the rest).
	Changed []string `json:"changed,omitempty"`
	More    int      `json:"more,omitempty"`
	// User is the login that ran it, a fact; By, From and Run are what the session claims:
	// the operator (remote.Whoami), the client's address and port, a CI run's URL.
	User string `json:"user,omitempty"`
	By   string `json:"by,omitempty"`
	From string `json:"from,omitempty"`
	Run  string `json:"run,omitempty"`
	// Msg is the line in words, from its kind's (Kind.Words).
	Msg string `json:"msg"`
	// Pid is the operation's process, Boot the kernel's boot id.
	Pid  int    `json:"pid,omitempty"`
	Boot string `json:"boot,omitempty"`
}

// TimeFormat is T's form.
const TimeFormat = "2006-01-02T15:04:05.000Z"

// Time is t as a line's T.
func Time(t time.Time) string { return t.UTC().Format(TimeFormat) }

// When is l's time, false when T does not read.
func (l Line) When() (time.Time, bool) {
	t, err := time.Parse(TimeFormat, l.T)
	return t, err == nil
}

// MaxList caps a list a line holds (Changed): the first ones, and how many more.
const MaxList = 20

// SetChanged puts names into l's list, the first MaxList and the count of the rest.
func (l *Line) SetChanged(names []string) {
	if len(names) > MaxList {
		l.Changed, l.More = slices.Clone(names[:MaxList]), len(names)-MaxList
		return
	}
	l.Changed, l.More = slices.Clone(names), 0
}

// Kind is one kind of line in the registry: its name, and its words for a line (Msg).
type Kind struct {
	Name string
	// Words is the line's Msg from its fields: lowercase, no final period.
	Words func(Line) string
}

// The kinds.
const (
	KindServerSetup = "server-setup"
	KindUpgrade     = "upgrade"
)

// Kinds is the registry, every kind once, which docs/activity.md lists: a line of another kind
// is never written, and a reader shows one it does not know by its Msg.
var Kinds = []Kind{
	{KindServerSetup, func(l Line) string {
		switch l.Result {
		case ResultOK:
			if len(l.Changed) == 0 {
				return "the server's setup applied, nothing to change"
			}
			return "the server's setup applied: " + listWords(l)
		case ResultRefused:
			return "the server's setup refused before anything changed"
		}
		if len(l.Changed) == 0 {
			return "the server's setup failed"
		}
		return "the server's setup failed, after it changed " + listWords(l)
	}},
	{KindUpgrade, func(l Line) string {
		w := "devopsy upgraded to " + l.V
		if l.Was != "" {
			w = "devopsy upgraded from " + l.Was + " to " + l.V
		}
		switch {
		case l.Result == ResultRefused:
			return w + ", its setup refused before anything changed"
		case l.Result != ResultOK && l.Result != "":
			return w + ", its setup's apply failed"
		case len(l.Changed) > 0:
			return w + ", its setup applied: " + listWords(l)
		}
		return w
	}},
}

// listWords is l's Changed in words, with how many more.
func listWords(l Line) string {
	w := strings.Join(l.Changed, ", ")
	if l.More > 0 {
		w += fmt.Sprintf(" and %d more", l.More)
	}
	return w
}

// KindOf is the registry's kind by its name.
func KindOf(name string) (Kind, bool) {
	i := slices.IndexFunc(Kinds, func(k Kind) bool { return k.Name == name })
	if i < 0 {
		return Kind{}, false
	}
	return Kinds[i], true
}

// Encode is l as one line of the log, its Msg from its kind's words and its time now when it
// has none, at most max bytes with its newline: a longer one has its Msg cut first, said in it,
// and its list (Changed) after. A kind not in the registry is an error: a line of devopsy's
// own is always one.
func Encode(l Line, now time.Time, max int) ([]byte, error) {
	k, ok := KindOf(l.Kind)
	if !ok {
		return nil, fmt.Errorf("activity: no kind %q", l.Kind)
	}
	if l.T == "" {
		l.T = Time(now)
	}
	l.Msg = k.Words(l)
	b, err := json.Marshal(l)
	if err != nil {
		return nil, err
	}
	for len(b)+1 > max {
		switch {
		case l.Msg != cutWords && len(l.Msg) > 0:
			l.Msg = cutWords
		case len(l.Changed) > 0:
			l.More += len(l.Changed)
			l.Changed = nil
		default:
			return nil, fmt.Errorf("activity: a %s line of %d bytes, over %d", l.Kind, len(b)+1, max)
		}
		if b, err = json.Marshal(l); err != nil {
			return nil, err
		}
	}
	return append(b, '\n'), nil
}

// cutWords is a line's Msg once cut to fit.
const cutWords = "(its words cut: the line was too long)"

// MaxLine is a line's cap, its newline included.
const MaxLine = 4096
