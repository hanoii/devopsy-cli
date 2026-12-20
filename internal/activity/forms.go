package activity

import (
	"maps"
	"net"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/hanoii/devopsy-cli/internal/report"
)

// What every field of a line may hold (internals/activity.md): one table, Forms, read by every
// writer that takes a field from words it did not make itself (the scripts' writer,
// --activity-write, and the door's claims, Claimed), and the closed lists some fields are one of
// (Steps, Places, Marks). A field off its form is dropped, the line still written.

// Steps are every step a formed end can carry, where an operation failed: a script's (act_ph, a
// snapshot take's steps, act_result's step, a sync's sync_step, act_fs and startedStep's) and
// those of the Go operations a project user's devopsy asks the door to write as claims
// (cmd/devopsy's phase* constants), held to this list by a test over the scripts and those
// constants. A Go operation's own end is written unformed: a step of an operation no claim
// carries (a --gc's, a project user's add's) is named there alone.
var Steps = []string{
	// A script's.
	"after", "before", "check", "data", "done", "finish", "images", "imported", "live",
	"log", "owners", "prepare", "prune", "receive", "remove", "run", "snapshot",
	"snapshots", "start", "stop", "switch", "sync", "tar", "uid", "copy", "leftovers", "mirror", "stopped",
	// A step past the switch that starts what the operation stopped (remote's startedStep).
	"release-record", "start-left", "restored",
	// A Go operation's.
	"clone", "streams", "export", "spool", "write", "land",
}

// Places are every place a cut operation's end may name (Line.At).
var Places = []string{AtSwitch, AtRestart, AtLive, AtDown, AtData, AtStopped, AtBefore, AtWipe, AtCopied, AtTars, AtTaken,
	AtDestroying, AtRemoving, AtMovedAside, AtRemoved, AtMadeAgain}

// Marks are every mark's code a note may name (Line.Mark).
var Marks = []string{MarkCopy, MarkSettled, MarkFinish, MarkImport, MarkRestore}

// Modes are a release's modes, an upload's Mode.
var Modes = []string{"build", "image"}

// The forms' patterns and caps.
var (
	// nameForm is a project's, an instance's or an environment's name (remote.ValidName, which
	// imports this package), as TestFormsTakeWhatTheirOwnersTake holds it, as every copied form.
	nameForm = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	// idForm is a release's or a snapshot's id.
	idForm = regexp.MustCompile(`^[0-9]{14}$`)
	// opForm is an invocation's id (remote.SyncIDPattern).
	opForm = regexp.MustCompile(`^[0-9]{1,20}\.[0-9a-f]{6}$`)
	// projectForm is a project user's id (door.ValidProjectID).
	projectForm = regexp.MustCompile(`^[0-9a-f]{16}$`)
	// wordForm is a name a list holds (services, variables, ids, a level's leftovers such as
	// .env): no space and nothing a shell or a reader would take for more, at most wordMax bytes.
	wordForm = regexp.MustCompile(`^[A-Za-z0-9_.][A-Za-z0-9_.:@/+-]*$`)
	// commandForm is a project command's name, or a capability's name and action
	// (cmd/devopsy's commandName).
	commandForm = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,99}( [A-Za-z0-9_][A-Za-z0-9._-]{0,99})?$`)
	// askedForm is what asked a lock wait: an operation's kind, a compose verb or one of
	// devopsy's flags, by name, at most wordMax bytes.
	askedForm = regexp.MustCompile(`^(--)?[a-z][a-z0-9]*(-[a-z0-9]+)*$`)
	// flagForm is a compose flag's name.
	flagForm = regexp.MustCompile(`^--?[A-Za-z0-9][A-Za-z0-9-]*$`)
	// versionForm is devopsy's version.
	versionForm = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z.+_-]*$`)
	// commitForm is a commit's id.
	commitForm = regexp.MustCompile(`^[0-9a-f]{7,64}$`)
	// keyForm is an SSH key's fingerprint, as ssh-keygen -l prints it.
	keyForm = regexp.MustCompile(`^SHA256:[A-Za-z0-9+/]{43}$`)
	// keysLineForm is a keys file's line's id.
	keysLineForm = regexp.MustCompile(`^[0-9a-f]{1,64}$`)
	// digestForm is a manifest's digest.
	digestForm = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	// bootForm is the kernel's boot id.
	bootForm = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	// loginForm is a project user's login, which devopsy makes (devopsy-<project>).
	loginForm = regexp.MustCompile(`^[a-z_][a-z0-9_.-]*\$?$`)
	// ServiceName is a compose service's name, as compose's schema takes one: what a line's
	// service, down and role hold, and changed beside its other words.
	ServiceName = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)
)

// The caps of what a form takes in bytes, and of the numbers.
const (
	wordMax    = 128
	envMax     = 255 - len("env:")
	loginMax   = 256
	branchMax  = 255
	imageMax   = 255
	byMax      = 256
	runMax     = 300
	commentMax = MaxComment
	listCount  = 1 << 20
	tookMax    = int64(366 * 24 * time.Hour / time.Millisecond)
)

// Form is a field's form: drop clears the field from a line where it holds what its form does
// not take, and leaves it where it does.
type Form struct{ drop func(l *Line) }

// Forms are every field's, by its JSON key: TestEveryFieldHasAForm fails a field of Line with
// none.
var Forms = map[string]Form{
	"t":         str(func(l *Line) *string { return &l.T }, timeForm(TimeFormat)),
	"as":        str(func(l *Line) *string { return &l.As }, matchCap(loginForm, 32)),
	"project":   str(func(l *Line) *string { return &l.Project }, matchCap(projectForm, 16)),
	"claim":     none(),
	"op":        str(func(l *Line) *string { return &l.Op }, matchCap(opForm, 32)),
	"kind":      str(func(l *Line) *string { return &l.Kind }, func(s string) bool { _, ok := KindOf(s); return ok }),
	"phase":     str(func(l *Line) *string { return &l.Phase }, oneOf([]string{PhaseStart, PhaseEnd, PhaseNote, PhaseExec})),
	"result":    str(func(l *Line) *string { return &l.Result }, oneOf(Results)),
	"step":      str(func(l *Line) *string { return &l.Step }, oneOf(Steps)),
	"exit":      num(func(l *Line) **int { return &l.Exit }, 0, 255),
	"step_exit": num(func(l *Line) **int { return &l.StepExit }, 0, 255),
	"at":        str(func(l *Line) *string { return &l.At }, oneOf(Places)),
	"env":       str(func(l *Line) *string { return &l.Env }, EnvForm),
	"release":   str(func(l *Line) *string { return &l.Release }, matchCap(idForm, 14)),
	"snapshot":  str(func(l *Line) *string { return &l.Snapshot }, matchCap(idForm, 14)),
	"service":   str(func(l *Line) *string { return &l.Service }, matchCap(ServiceName, wordMax)),
	"parent":    str(func(l *Line) *string { return &l.Parent }, addressForm),
	"child":     str(func(l *Line) *string { return &l.Child }, addressForm),
	"mark":      str(func(l *Line) *string { return &l.Mark }, oneOf(Marks)),
	"took": {drop: func(l *Line) {
		if l.Took != nil && (*l.Took < 0 || *l.Took > tookMax) {
			l.Took = nil
		}
	}},
	"v":           str(func(l *Line) *string { return &l.V }, matchCap(versionForm, 64)),
	"was":         str(func(l *Line) *string { return &l.Was }, matchCap(versionForm, 64)),
	"commit":      str(func(l *Line) *string { return &l.Commit }, matchCap(commitForm, 64)),
	"branch":      str(func(l *Line) *string { return &l.Branch }, branchForm),
	"dirty":       none(),
	"mode":        str(func(l *Line) *string { return &l.Mode }, oneOf(Modes)),
	"role":        str(func(l *Line) *string { return &l.Role }, matchCap(ServiceName, wordMax)),
	"prev":        str(func(l *Line) *string { return &l.Prev }, matchCap(idForm, 14)),
	"down":        list(func(l *Line) (*[]string, *int) { return &l.Down, &l.DownMore }, matchCap(ServiceName, wordMax)),
	"downmore":    count(func(l *Line) *int { return &l.DownMore }),
	"changed":     list(func(l *Line) (*[]string, *int) { return &l.Changed, &l.More }, either(matchCap(wordForm, wordMax), matchCap(ServiceName, wordMax))),
	"more":        count(func(l *Line) *int { return &l.More }),
	"same":        list(func(l *Line) (*[]string, *int) { return &l.Same, &l.SameMore }, matchCap(wordForm, wordMax)),
	"same_more":   count(func(l *Line) *int { return &l.SameMore }),
	"verb":        str(func(l *Line) *string { return &l.Verb }, matchCap(askedForm, 32)),
	"command":     str(func(l *Line) *string { return &l.Command }, matchCap(commandForm, 201)),
	"redirected":  list(func(l *Line) (*[]string, *int) { return &l.Redirected, nil }, matchCap(flagForm, 64)),
	"interactive": none(),
	"tty":         none(),
	"port": {drop: func(l *Line) {
		if l.Port < 0 || l.Port > 65535 {
			l.Port = 0
		}
	}},
	"what":       str(func(l *Line) *string { return &l.What }, matchCap(wordForm, 64)),
	"shown":      none(),
	"key":        str(func(l *Line) *string { return &l.Key }, matchCap(keyForm, 50)),
	"comment":    str(func(l *Line) *string { return &l.Comment }, textCap(commentMax)),
	"restricted": none(),
	"line":       str(func(l *Line) *string { return &l.KeysLine }, matchCap(keysLineForm, 64)),
	"for":        str(func(l *Line) *string { return &l.For }, matchCap(nameForm, envMax)),
	"lock":       str(func(l *Line) *string { return &l.Lock }, oneOf(Locks)),
	"held":       str(func(l *Line) *string { return &l.Held }, textCap(MaxHeld)),
	"asked":      str(func(l *Line) *string { return &l.Asked }, matchCap(askedForm, 64)),
	"code":       str(func(l *Line) *string { return &l.Code }, func(s string) bool { _, ok := report.CodeOf(s); return ok }),
	"freed": {drop: func(l *Line) {
		if l.Freed < 0 {
			l.Freed = 0
		}
	}},
	"left":   count(func(l *Line) *int { return &l.Left }),
	"count":  count(func(l *Line) *int { return &l.Count }),
	"hour":   str(func(l *Line) *string { return &l.Hour }, timeForm(HourFormat)),
	"last":   str(func(l *Line) *string { return &l.Last }, timeForm(TimeFormat)),
	"flags":  list(func(l *Line) (*[]string, *int) { return &l.Flags, nil }, matchCap(flagForm, 64)),
	"image":  str(func(l *Line) *string { return &l.Image }, textCap(imageMax)),
	"digest": str(func(l *Line) *string { return &l.Digest }, matchCap(digestForm, 71)),
	"capped": str(func(l *Line) *string { return &l.Capped }, func(s string) bool { _, ok := KindOf(s); return ok }),
	"user":   str(func(l *Line) *string { return &l.User }, userForm),
	"by":     str(func(l *Line) *string { return &l.By }, textCap(byMax)),
	"from":   str(func(l *Line) *string { return &l.From }, fromForm),
	"run":    str(func(l *Line) *string { return &l.Run }, runForm),
	"msg":    none(),
	"pid": {drop: func(l *Line) {
		if l.Pid <= 1 {
			l.Pid = 0
		}
	}},
	"boot": str(func(l *Line) *string { return &l.Boot }, matchCap(bootForm, 36)),
}

// Formed is l with every field off its form dropped (Forms): what a writer takes from words it
// did not make itself, a script's options or a project user's ask.
func Formed(l Line) Line {
	for _, name := range formOrder {
		Forms[name].drop(&l)
	}
	return l
}

// formOrder is Forms' keys, sorted: Formed applies them in one order, whatever a map's.
var formOrder = slices.Sorted(maps.Keys(Forms))

// Fits says whether value is a form of the string field name (Forms), false for a field with no
// such form.
func Fits(name, value string) bool {
	f, ok := Forms[name]
	if !ok || value == "" {
		return false
	}
	var l Line
	set, ok := fieldsOf(&l)[name]
	if !ok || set.Kind() != reflect.String {
		return false
	}
	set.SetString(value)
	f.drop(&l)
	return set.String() == value
}

// JSONKey is field's JSON key, "" for none.
func JSONKey(field reflect.StructField) string {
	name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
	return name
}

// str is the form of a string field at get, its value kept where ok says so.
func str(get func(*Line) *string, ok func(string) bool) Form {
	return Form{drop: func(l *Line) {
		if p := get(l); *p != "" && !ok(*p) {
			*p = ""
		}
	}}
}

// num is the form of a number field at get, kept within lo and hi.
func num(get func(*Line) **int, lo, hi int) Form {
	return Form{drop: func(l *Line) {
		if p := get(l); *p != nil && (**p < lo || **p > hi) {
			*p = nil
		}
	}}
}

// count is the form of a count, from 0 to listCount (countForm).
func count(get func(*Line) *int) Form {
	return Form{drop: func(l *Line) { countForm(get(l)) }}
}

// countForm holds the count at p to its form: one off it (below 0, past listCount) is 0.
func countForm(p *int) {
	if *p < 0 || *p > listCount {
		*p = 0
	}
}

// addCounted adds n names to the count at p, within its form: the count held to it first
// (countForm), the sum then capped at listCount. Every site that counts names it drops goes
// through it (list, shrink), so a list and its count are one form in any order.
func addCounted(p *int, n int) {
	countForm(p)
	*p = min(*p+n, listCount)
}

// either takes a value either of a or b takes.
func either(a, b func(string) bool) func(string) bool {
	return func(s string) bool { return a(s) || b(s) }
}

// list is the form of a list at get, each of its names kept where ok says so, MaxList at most;
// every name it drops, off its form or past MaxList, counted in its count (more, addCounted; nil
// for a list with none, which keeps MaxList alone).
func list(get func(*Line) (*[]string, *int), ok func(string) bool) Form {
	return Form{drop: func(l *Line) {
		names, more := get(l)
		kept := slices.DeleteFunc(slices.Clone(*names), func(n string) bool { return !ok(n) })
		dropped := len(*names) - len(kept)
		if len(kept) > MaxList {
			dropped += len(kept) - MaxList
			kept = kept[:MaxList]
		}
		if more != nil {
			addCounted(more, dropped)
		}
		if len(kept) == 0 {
			kept = nil
		}
		*names = kept
	}}
}

// none is the form of a field any value of whose type takes (a boolean), or one built by the
// writer alone (msg).
func none() Form { return Form{drop: func(*Line) {}} }

// oneOf takes a value of list.
func oneOf(list []string) func(string) bool {
	return func(s string) bool { return slices.Contains(list, s) }
}

// matchCap takes a value of re's within max bytes.
func matchCap(re *regexp.Regexp, max int) func(string) bool {
	return func(s string) bool { return len(s) <= max && re.MatchString(s) }
}

// textCap takes words of one line within max bytes: valid UTF-8, no control character, no bidi
// control.
func textCap(max int) func(string) bool {
	return func(s string) bool {
		if len(s) > max || !utf8.ValidString(s) {
			return false
		}
		for _, r := range s {
			if unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) {
				return false
			}
		}
		return true
	}
}

// timeForm takes a time in layout.
func timeForm(layout string) func(string) bool {
	return func(s string) bool {
		_, err := time.Parse(layout, s)
		return err == nil
	}
}

// EnvForm takes an environment's directory form, <project>/[<instance>/]<environment>, or a
// level's, <project>/ or <project>/<instance>/, each part a name, within envMax (a claim's name's
// cap, uids.EnvOwner, which caps no part): a project's name alone is neither.
func EnvForm(s string) bool {
	if len(s) > envMax {
		return false
	}
	level := strings.HasSuffix(s, "/")
	parts := strings.Split(strings.TrimSuffix(s, "/"), "/")
	if level && len(parts) > 2 || !level && (len(parts) < 2 || len(parts) > 3) {
		return false
	}
	for _, p := range parts {
		if !nameForm.MatchString(p) {
			return false
		}
	}
	return true
}

// userForm takes a login as the deploy user's record and an address take one (remote.LoginName),
// within loginMax, in UTF-8, which a line's JSON keeps.
func userForm(s string) bool {
	return s != "" && len(s) <= loginMax && utf8.ValidString(s) && !strings.HasPrefix(s, "-") &&
		!strings.ContainsAny(s, "@[]/:"+" \t'\"`$\\;&|<>(){}*?!#~,=") && !strings.ContainsFunc(s, unicode.IsControl)
}

// addressForm takes a sync's other side as a deploy user's line names it, a resolved address:
// [<server>:][<instance>/]<environment> within its cap, one word with no control character.
func addressForm(s string) bool {
	if !textCap(512)(s) || strings.ContainsAny(s, " \t") {
		return false
	}
	_, env := cutServer(s)
	return sideForm(env)
}

// cutServer cuts an address's server off: the part before its last colon, none without one (an
// IPv6 server is in brackets, and an environment holds no colon).
func cutServer(address string) (server, env string) {
	if i := strings.LastIndexByte(address, ':'); i >= 0 {
		return address[:i], address[i+1:]
	}
	return "", address
}

// sideForm takes [<instance>/]<environment>, each a name.
func sideForm(s string) bool {
	parts := strings.Split(s, "/")
	if len(parts) > 2 {
		return false
	}
	for _, p := range parts {
		if !nameForm.MatchString(p) {
			return false
		}
	}
	return true
}

// branchForm takes a branch's name as git takes one, within branchMax.
func branchForm(s string) bool {
	return textCap(branchMax)(s) && !strings.ContainsAny(s, " \t~^:?*[\\") && !strings.Contains(s, "..")
}

// fromForm takes a client's address and port (net.JoinHostPort's).
func fromForm(s string) bool {
	host, port, err := net.SplitHostPort(s)
	if err != nil || net.ParseIP(host) == nil {
		return false
	}
	_, err = strconv.ParseUint(port, 10, 16)
	return err == nil
}

// runForm takes a CI run's URL as a session carries one: https, within runMax, one word.
func runForm(s string) bool {
	return strings.HasPrefix(s, "https://") && textCap(runMax)(s) && !strings.ContainsAny(s, " \t")
}

// fieldsOf are l's fields by their JSON keys, settable.
func fieldsOf(l *Line) map[string]reflect.Value {
	v := reflect.ValueOf(l).Elem()
	t := v.Type()
	fields := make(map[string]reflect.Value, t.NumField())
	for i := range t.NumField() {
		fields[JSONKey(t.Field(i))] = v.Field(i)
	}
	return fields
}
