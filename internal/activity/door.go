package activity

import (
	"fmt"
	"slices"
	"strings"
)

// The lines the door writes for a project user: what it let through (a fact), each with As and
// Project, never a caller's word.

// The door's own kinds, none ever asked by a project user's devopsy.
const (
	// KindDoorRequest is a request other than compose the door let through that changes
	// something, What its class (DoorClasses).
	KindDoorRequest = "door-request"
	// KindImageFetch is an image the door starts to copy from its registry and load for a
	// project, Image the reference asked and Digest the manifest's.
	KindImageFetch = "image-fetch"
	// KindSyncKeyAdded is a sync's key the door authorized for a project user's login, Key its
	// fingerprint, Env the child's environment, Op the sync's id.
	KindSyncKeyAdded = "sync-key-added"
	// KindDoorRefused is a request the door refused: Asked the compose verb or the request's
	// word where it is one the door knows, Exit its kind's (DoorRefusalExits), What
	// DoorRefusedVet where a vet's verdict refused it, Code a code said for the admin with it.
	KindDoorRefused = "door-refused"
	// KindNotWritten stands for lines past a cap (DoorLines' caps): Capped their kind, and by
	// the cap Env, Verb or What.
	KindNotWritten = "not-written"
)

// The classes of a door's request (Line.What on a door-request), what door.Decide came to,
// from a closed list: each its own, and a util container's its form's name (DoorFormClass).
const (
	DoorRemoved       = "rm"
	DoorImageRemoved  = "image-rm"
	DoorClaimsDropped = "image-prune"
	DoorVolumeMade    = "volume"
	DoorHoldTagged    = "tag"
	DoorUtilBuilt     = "build"
	DoorRelay         = "relay"
	DoorServed        = "serve"
	DoorStream        = "stream"
	// DoorRead is the class of a request that only reads, which writes no line: a listing, an
	// inspect, the version (and the util containers that read, DoorReadForms). A pull is one
	// too: what it changes is its fetch, an image-fetch line of its own.
	DoorRead = "read"
)

// doorClassWords are each class's words on a door-request line.
var doorClassWords = map[string]string{
	DoorRemoved:       "a container removed",
	DoorImageRemoved:  "an image removed",
	DoorClaimsDropped: "the project's claimed images let go",
	DoorVolumeMade:    "a volume made",
	DoorHoldTagged:    "an image tagged for a release",
	DoorUtilBuilt:     "devopsy's util image built",
	DoorRelay:         "a forward's relay started, in a service's network",
	DoorServed:        "a sync's data served out",
	DoorStream:        "a restore's data streamed in",
}

// DoorGate is what an action the door serves does, for when its line cannot be written: one
// that starts something or gives access is refused for now then, one that stops or removes
// goes through (DoorGateOf).
type DoorGate int

const (
	// DoorStarts: it starts something or gives access (a container run, an image fetched, a
	// key added, data served or written).
	DoorStarts DoorGate = iota
	// DoorStops: it stops or removes, which a full disk must never keep from going.
	DoorStops
)

// doorGates is every action that writes a line behind the door, once, by its kind and its
// compose verb or request class (doorAction): the one place what an action does is decided.
var doorGates = map[string]DoorGate{
	"compose build": DoorStarts, "compose create": DoorStarts, "compose exec": DoorStarts,
	"compose pull": DoorStarts, "compose restart": DoorStarts, "compose run": DoorStarts,
	"compose start": DoorStarts, "compose up": DoorStarts,
	"compose down": DoorStops, "compose kill": DoorStops, "compose rm": DoorStops, "compose stop": DoorStops,
	// A kill with a signal of the caller's choice stops nothing the door can tell (a SIGHUP
	// reloads, a SIGCONT resumes); a plain one is a SIGKILL.
	"compose kill -s": DoorStarts,
	// A stop with a time of the caller's typing ends its containers when the caller says, below
	// zero never: no value is read, a long time being as good as none.
	"compose stop -t": DoorStarts, "compose stop --timeout": DoorStarts,
	"compose down -t": DoorStarts, "compose down --timeout": DoorStarts,
	// A stop under a file whose services hold a pre_stop hook runs the hook's command in the
	// running containers first, as an exec does (DoorPreStop, the site's fact).
	"compose stop " + DoorPreStop: DoorStarts, "compose down " + DoorPreStop: DoorStarts,
	"compose rm -s " + DoorPreStop: DoorStarts, "compose rm -fs " + DoorPreStop: DoorStarts, "compose rm -fsv " + DoorPreStop: DoorStarts,

	"request " + DoorRemoved: DoorStops, "request " + DoorImageRemoved: DoorStops, "request " + DoorClaimsDropped: DoorStops,
	"request " + DoorVolumeMade: DoorStarts, "request " + DoorHoldTagged: DoorStarts, "request " + DoorUtilBuilt: DoorStarts,
	"request " + DoorRelay: DoorStarts, "request " + DoorServed: DoorStarts, "request " + DoorStream: DoorStarts,
	"request " + DoorFormClass("removal"): DoorStops, "request " + DoorFormClass("empty"): DoorStops,
	"request " + DoorFormClass("owners"): DoorStarts, "request " + DoorFormClass("volume owner"): DoorStarts,
	"request " + DoorFormClass("export"): DoorStarts, "request " + DoorFormClass("import"): DoorStarts,
	"request " + DoorFormClass("clone"): DoorStarts, "request " + DoorFormClass("snapshot tar"): DoorStarts,
	"request " + DoorFormClass("share"): DoorStarts, "request " + DoorFormClass("rsync"): DoorStarts,
	"request " + DoorFormClass("receive"): DoorStarts, "request " + DoorFormClass("daemon"): DoorStarts,

	KindImageFetch: DoorStarts, KindSyncKeyAdded: DoorStarts,
}

// DoorPreStop is the fact a compose request's site hands with its line where the checked file
// it is handed holds a service with a pre_stop hook (DoorGateOf's facts): the line gains no field.
const DoorPreStop = "pre_stop"

// doorAction is the action l is the line of, as doorGates names it, the most precise first: a
// compose verb with the flag that changes what it does and a fact its site handed (a pre_stop
// hook), then with the fact alone, then with the flag alone (kill's -s, stop's -t), then alone.
func doorAction(l Line, facts ...string) string {
	switch l.Kind {
	case KindCompose:
		verb := "compose " + l.Verb
		var tries []string
		for _, fact := range facts {
			for _, f := range l.Flags {
				tries = append(tries, verb+" "+f+" "+fact)
			}
			tries = append(tries, verb+" "+fact)
		}
		for _, f := range l.Flags {
			tries = append(tries, verb+" "+f)
		}
		for _, a := range tries {
			if _, ok := doorGates[a]; ok {
				return a
			}
		}
		return verb
	case KindDoorRequest:
		return "request " + l.What
	}
	return l.Kind
}

// DoorClassed says whether the action l is the line of is in doorGates.
func DoorClassed(l Line) bool {
	_, ok := doorGates[doorAction(l)]
	return ok
}

// DoorGateOf is what the action l is the line of does (doorGates): one no entry names starts
// something, so that an action added with no entry is refused rather than let through unseen.
func DoorGateOf(l Line, facts ...string) DoorGate {
	if g, ok := doorGates[doorAction(l, facts...)]; ok {
		return g
	}
	return DoorStarts
}

// DoorFormClass is the class of a util container of the door's form name (internal/door's
// forms), its spaces dashes.
func DoorFormClass(form string) string { return "form:" + strings.ReplaceAll(form, " ", "-") }

// DoorReadForms are the util containers' forms that only read: their requests write no line.
var DoorReadForms = []string{"probe", "space", "du", "volume roots"}

// DoorClassReads says whether class is one of a request that only reads (DoorRead, a form of
// DoorReadForms): every other class is written, one not known among them.
func DoorClassReads(class string) bool {
	if class == DoorRead {
		return true
	}
	return slices.ContainsFunc(DoorReadForms, func(f string) bool { return DoorFormClass(f) == class })
}

// doorRequestWords are a door-request's words: what the request came to, by its class.
func doorRequestWords(l Line) string {
	if w, ok := doorClassWords[l.What]; ok {
		return w
	}
	if form, ok := strings.CutPrefix(l.What, "form:"); ok && form != "" {
		return "a util container ran: " + strings.ReplaceAll(form, "-", " ")
	}
	return "a request let through"
}

// DoorRefusedVet is a door-refused line's What where a vet's verdict refused the request.
const DoorRefusedVet = "vet"

// DoorRefusalExits are the door's exits for a refusal's kinds, as its judge answers them
// (cmd/devopsy's kindExits): to fix, for now, a wait that ran out, what kept it from telling.
// A door-refused line's Exit is one of them, whatever its request exited.
var DoorRefusalExits = map[int]string{2: "to fix", 4: "for now", 5: "a wait ran out", 3: "the door could not tell"}

// DoorAskedWords are what a door-refused line says of the door's own requests it names in asked
// (cmd/devopsy's doorRequests), each its own words: its word is the door's, never the project
// user's. A compose verb is said as it is.
var DoorAskedWords = map[string]string{
	"entries":       "making the directories of a compose file's bind mounts",
	"mnt":           "making an environment's mnt directory",
	"entry":         "making a bind mount's directory",
	"clone":         "making the directory for a sync's copy",
	"mark":          "marking a sync's copy complete",
	"compose":       "a compose command",
	"judge":         "checking a compose file before a start",
	"request":       "a Docker request",
	"sync-key":      "authorizing a sync's key",
	"firewall":      "reading the firewall",
	"uids":          "claiming an environment's uids",
	"free":          "freeing a removed environment's uids",
	"uid-claims":    "reading the project's uid claims",
	"activity":      "writing a line to the activity log",
	"activity-read": "reading the activity log",
}

// doorRefusedWords are a door-refused line's: what was asked, by the vet or not, and its kind.
func doorRefusedWords(l Line) string {
	w := "the door refused"
	if a, ok := DoorAskedWords[l.Asked]; ok {
		w += " " + a
	} else if l.Asked != "" {
		w += " " + l.Asked
	} else {
		w += " a request"
	}
	if l.What == DoorRefusedVet {
		w += ", by a vet's verdict"
	}
	if l.Exit != nil {
		if k, ok := DoorRefusalExits[*l.Exit]; ok {
			w += " (" + k + ")"
		}
	}
	return w
}

// imageFetchWords are an image-fetch's: the reference as named, and the digest fetched.
func imageFetchWords(l Line) string {
	w := "fetching " + l.Image + " from its registry"
	if l.Digest != "" {
		w += " (" + shortDigest(l.Digest) + ")"
	}
	return w
}

// shortDigest is digest's algorithm and its first 12 hex digits.
func shortDigest(digest string) string {
	alg, hex, ok := strings.Cut(digest, ":")
	if !ok || len(hex) <= 12 {
		return digest
	}
	return alg + ":" + hex[:12]
}

// syncKeyWords are a sync-key-added's: the key by its fingerprint, the environment it is for.
func syncKeyWords(l Line) string {
	w := "a sync's key " + l.Key + " authorized"
	if l.Env != "" {
		w += " for " + l.Env
	}
	return w
}

// notWrittenWords are a not-written line's, the door's own: what it stands for, the door's lines
// or a project user's claims, past a cap on which environment, or past their total in its
// project's (for), by its kind and its verb or class, the count saying how many (countWords).
func notWrittenWords(l Line) string {
	what, past := "lines", "cap"
	if l.Claim {
		what = "claims"
	}
	switch {
	case l.Env != "":
		past += " on " + l.Env
	case l.For != "":
		past = "total in " + l.For + "'s environments"
	default:
		past = "total"
	}
	w := what + " past their " + past + " not written: " + l.Capped
	switch {
	case l.Verb != "":
		w += " " + l.Verb
	case l.What != "":
		if c, ok := doorClassWords[l.What]; ok {
			w += " (" + c + ")"
		} else if form, ok := strings.CutPrefix(l.What, "form:"); ok {
			w += " (a util container: " + strings.ReplaceAll(form, "-", " ") + ")"
		}
	}
	return w
}

// doorKinds are the door's own kinds in the registry (Kinds).
var doorKinds = []Kind{
	{Name: KindDoorRequest, Phase: PhaseExec, Words: doorRequestWords, CountKey: func(l Line) (Line, bool) {
		return Line{Kind: l.Kind, Phase: l.Phase, Env: l.Env, What: l.What, As: l.As, Project: l.Project}, true
	}},
	{Name: KindImageFetch, Phase: PhaseNote, Words: imageFetchWords},
	{Name: KindSyncKeyAdded, Phase: PhaseEnd, Words: syncKeyWords},
	{Name: KindDoorRefused, Phase: PhaseNote, Words: doorRefusedWords, CountKey: func(l Line) (Line, bool) {
		return Line{Kind: l.Kind, Phase: l.Phase, Env: l.Env, Asked: l.Asked, Exit: l.Exit, What: l.What, Code: l.Code, As: l.As, Project: l.Project}, true
	}},
	{Name: KindNotWritten, Phase: PhaseNote, Words: notWrittenWords, CountKey: func(l Line) (Line, bool) {
		return Line{Kind: l.Kind, Phase: l.Phase, Env: l.Env, For: l.For, Capped: l.Capped, Verb: l.Verb, What: l.What, As: l.As, Project: l.Project, Claim: l.Claim}, true
	}},
}

// MaxDoorLine is a line's cap the door writes for a project user, fact or claim, its newline
// included: within it every line encodes (Encode), its words and its lists cut as needed.
const MaxDoorLine = 1024

// MaxDoorEnv caps a door line's Env in bytes: one past it is written as the project's level
// (DoorEnv), so the line says less, never nothing, and never another environment's name by a
// cut.
const MaxDoorEnv = 200

// DoorEnv is env as a door line holds it: as it is within MaxDoorEnv, else its project's
// level, <project>/.
func DoorEnv(env string) string {
	if len(env) <= MaxDoorEnv {
		return env
	}
	project, _, _ := strings.Cut(env, "/")
	if len(project)+1 > MaxDoorEnv {
		return ""
	}
	return project + "/"
}

// shrink drops one more of l's fields Encode can do without, in its order: its words cut, then
// what a session claims (Run, By, From), then its lists counted (Same, Changed, Down), then
// every other field its kind can do without, down to a line that always fits (t, kind, phase,
// result, op, env, user, as, project, claim). False once nothing is left to drop.
func shrink(l *Line) bool {
	switch {
	case l.Msg != cutWords && len(l.Msg) > 0:
		l.Msg = cutWords
	case len(l.Same) > 0:
		addCounted(&l.SameMore, len(l.Same))
		l.Same = nil
	case len(l.Changed) > 0:
		addCounted(&l.More, len(l.Changed))
		l.Changed = nil
	case l.Run != "":
		l.Run = ""
	case l.By != "":
		l.By = ""
	case l.From != "":
		l.From = ""
	case len(l.Down) > 0:
		addCounted(&l.DownMore, len(l.Down))
		l.Down = nil
	default:
		return dropOptional(l)
	}
	return true
}

// dropOptional drops the first of l's optional fields that holds something, false for none.
func dropOptional(l *Line) bool {
	for _, f := range []*string{&l.Held, &l.Comment, &l.Image, &l.Digest, &l.Service, &l.Parent, &l.Child,
		&l.Release, &l.Snapshot, &l.Prev, &l.Command, &l.What, &l.Key, &l.KeysLine, &l.For, &l.Commit,
		&l.Branch, &l.Role, &l.Asked, &l.Lock, &l.Code, &l.Step, &l.At, &l.Mark, &l.Verb, &l.Mode,
		&l.V, &l.Was, &l.Hour, &l.Last, &l.Boot, &l.Capped} {
		if *f != "" {
			*f = ""
			return true
		}
	}
	switch {
	case len(l.Flags) > 0:
		l.Flags = nil
	case len(l.Redirected) > 0:
		l.Redirected = nil
	default:
		return false
	}
	return true
}

// errTooLong is Encode's for a line that does not fit even with every field it can do without
// dropped.
func errTooLong(l Line, n, max int) error {
	return fmt.Errorf("activity: a %s line of %d bytes, over %d", l.Kind, n, max)
}
