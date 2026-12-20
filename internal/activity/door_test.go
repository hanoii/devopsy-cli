package activity

import (
	"encoding/json"
	"math/rand/v2"
	"strings"
	"testing"
	"time"
)

// randomWord is a word of n bytes drawn from what a caller can put in a field: quotes, escapes,
// control bytes, bytes that are no UTF-8, the log's own line start.
func randomWord(r *rand.Rand, n int) string {
	pieces := []string{`"`, `\`, "\n", "\x00", "\xff", "é", lineStart, "a", "Z", "<", "/", " "}
	var b strings.Builder
	for b.Len() < n {
		b.WriteString(pieces[r.IntN(len(pieces))])
	}
	return b.String()
}

// randomDoorLine is a door's line of a kind of the registry whose every field a caller can
// reach holds random words of random lengths, its Env, User, As and Project within the bounds
// the door holds them to (MaxDoorEnv, a login's name, an id).
func randomDoorLine(r *rand.Rand) Line {
	w := func() string { return randomWord(r, r.IntN(1200)) }
	list := func() []string {
		var l []string
		for range r.IntN(MaxList + 1) {
			l = append(l, w())
		}
		return l
	}
	k := Kinds[r.IntN(len(Kinds))]
	exit := r.IntN(256)
	return Line{Op: "1764597611.3fa2c1", Kind: k.Name, Phase: k.Phase, Result: ResultOK, Step: w(), Exit: &exit,
		Env: "shop/" + strings.Repeat("e", r.IntN(MaxDoorEnv-5)), Release: w(), Snapshot: w(), Service: w(), Parent: w(),
		Child: w(), Mark: w(), V: w(), Was: w(), Commit: w(), Branch: w(), Mode: w(), Role: w(), Prev: w(), Down: list(),
		Changed: list(), Same: list(), Verb: w(), Command: w(), Redirected: list(), What: w(), Key: w(), Comment: w(),
		KeysLine: w(), For: w(), Lock: w(), Held: w(), Asked: w(), Code: w(), Flags: list(), Image: w(), Digest: w(),
		Capped: w(), Hour: w(), Last: w(), User: strings.Repeat("u", 32), As: "devopsy-" + strings.Repeat("s", 24),
		Project: "0123456789abcdef", Claim: r.IntN(2) == 0, By: w(), From: w(), Run: w(), Boot: w(), Pid: r.Int()}
}

// A door's line always encodes, whatever its fields' lengths and bytes: a line of MaxDoorLine
// at most that parses, its kind, env, as and project whole, so a caller choosing a field's
// length never unwrites a line. The deploy user's lines keep their cap (TestEncodeCaps).
func TestDoorLineAlwaysEncodes(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewPCG(1, 2))
	now := time.Now()
	for range 60 {
		l := randomDoorLine(r)
		b, err := Encode(l, now, MaxDoorLine)
		if err != nil {
			t.Fatalf("%s: %v", l.Kind, err)
		}
		var got Line
		if len(b) > MaxDoorLine || json.Unmarshal(b, &got) != nil {
			t.Fatalf("%s: a line of %d bytes that parses %v", l.Kind, len(b), json.Unmarshal(b, &got) == nil)
		}
		if got.Kind != l.Kind || got.Env != l.Env || got.As != l.As || got.Project != l.Project || got.Claim != l.Claim || got.Op != l.Op || got.User != l.User {
			t.Errorf("%s: kept %q %q %q %q, want %q %q %q %q", l.Kind, got.Kind, got.Env, got.As, got.Project, l.Kind, l.Env, l.As, l.Project)
		}
	}
}

// DoorEnv keeps an environment's name whole or says its project's level, never a cut name.
func TestDoorEnv(t *testing.T) {
	t.Parallel()
	long := "shop/" + strings.Repeat("x", MaxDoorEnv)
	for env, want := range map[string]string{"shop/prod": "shop/prod", "shop/eu/prod": "shop/eu/prod", long: "shop/", "": ""} {
		if got := DoorEnv(env); got != want {
			t.Errorf("%.20q: %q, want %q", env, got, want)
		}
	}
}

// The door's kinds' words name what they stand for, from their fields alone: a request by its
// class, never one it does not know as a known one; a refusal by what was asked and its kind; a
// line past a cap by its kind and its verb or class.
func TestDoorKindsWords(t *testing.T) {
	t.Parallel()
	two, four := 2, 4
	for _, c := range []struct {
		l    Line
		want string
	}{
		{Line{Kind: KindDoorRequest, What: DoorRemoved}, "a container removed"},
		{Line{Kind: KindDoorRequest, What: DoorFormClass("volume owner")}, "a util container ran: volume owner"},
		{Line{Kind: KindDoorRequest, What: "unknown"}, "a request let through"},
		{Line{Kind: KindImageFetch, Image: "registry.example.com/shop/web:1", Digest: "sha256:0123456789abcdef0123"}, "fetching registry.example.com/shop/web:1 from its registry (sha256:0123456789ab)"},
		{Line{Kind: KindSyncKeyAdded, Key: "SHA256:abc", Env: "shop/dev"}, "a sync's key SHA256:abc authorized for shop/dev"},
		{Line{Kind: KindDoorRefused, Asked: "up", Exit: &two}, "the door refused up (to fix)"},
		{Line{Kind: KindDoorRefused, Asked: "up", What: DoorRefusedVet, Exit: &four}, "the door refused up, by a vet's verdict (for now)"},
		{Line{Kind: KindDoorRefused, Asked: "activity-read", Exit: &four}, "the door refused reading the activity log (for now)"},
		{Line{Kind: KindDoorRefused}, "the door refused a request"},
		{Line{Kind: KindNotWritten, Capped: KindCompose, Verb: "up", Env: "shop/prod"}, "lines past their cap on shop/prod not written: compose up"},
		{Line{Kind: KindNotWritten, Capped: KindDoorRequest, What: DoorRemoved, For: "shop"}, "lines past their total in shop's environments not written: door-request (a container removed)"},
		// The door's lines about a project user's claims, never one of them.
		{Line{Kind: KindNotWritten, Capped: KindSwitch, Env: "shop/prod", Claim: true}, "claims past their cap on shop/prod not written: switch"},
		{Line{Kind: KindNotWritten, Capped: KindSnapshot, For: "shop", Claim: true}, "claims past their total in shop's environments not written: snapshot"},
	} {
		k, _ := KindOf(c.l.Kind)
		if got := k.Words(c.l); got != c.want {
			t.Errorf("%s: %q, want %q", c.l.Kind, got, c.want)
		}
	}
	for _, class := range []string{DoorRead, DoorFormClass("probe"), DoorFormClass("space"), DoorFormClass("du"), DoorFormClass("volume roots")} {
		if !DoorClassReads(class) {
			t.Errorf("%s: written, as a request that changes something", class)
		}
	}
	for _, class := range []string{DoorRemoved, DoorFormClass("rsync"), "", "unknown"} {
		if DoorClassReads(class) {
			t.Errorf("%q: taken for a read", class)
		}
	}
}

// smallestPage is the smallest page size of a system devopsy runs on (4 KiB on amd64 and
// arm64), the unit a write to the log can be cut at.
const smallestPage = 4096

// No line is longer than a page, its newline included: a cut falls only between two pages, so
// with lines within one the write after a cut holds a newline or fits in its page whole, and
// pieces of cut lines never add up to one line past the reader's 64 KiB, which would drop the
// next whole line, anyone's, from every read and every turn's count. A cap raised past a page
// brings that back with nothing else failing.
func TestLinesFitAPage(t *testing.T) {
	t.Parallel()
	if MaxLine > smallestPage || MaxDoorLine > smallestPage {
		t.Errorf("MaxLine %d, MaxDoorLine %d: a line past a page (%d) lets cut pieces join", MaxLine, MaxDoorLine, smallestPage)
	}
}

// A line says whose it is in its first keys, after t: as, project and claim, so a line cut short
// anywhere after them still says it was a project user's, and a claim.
func TestLinesSayWhoseFirst(t *testing.T) {
	t.Parallel()
	l := Line{T: "2026-12-01T14:02:11.412Z", Kind: KindRelease, Phase: PhaseEnd, Result: ResultOK, Env: "shop/prod", User: "devopsy", As: "devopsy-shop", Project: "00000000000000aa", Claim: true}
	b, err := Encode(l, time.Now(), MaxDoorLine)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"t":"2026-12-01T14:02:11.412Z","as":"devopsy-shop","project":"00000000000000aa","claim":true,`; !strings.HasPrefix(string(b), want) {
		t.Errorf("a line starts %q, want %q", b, want)
	}
}

// A stop that runs a command or whose end is its caller's to set is a start, refused when its
// line is not taken: a kill with a signal of the caller's choice (-s), a stop or a down with a
// time typed, and a stop, a down or an rm that stops under a file with a pre_stop hook. A plain
// kill, an rm that does not stop, and a stop or a down with no time under a file with no hook
// (a down by name, which hands no file, among them) stay stops, a kill or an rm with no -s
// under a hook too.
func TestDoorGateOfAStop(t *testing.T) {
	t.Parallel()
	compose := func(verb string, flags ...string) Line { return Line{Kind: KindCompose, Verb: verb, Flags: flags} }
	for _, c := range []struct {
		l    Line
		hook bool
		gate DoorGate
	}{
		{compose("kill", "-s"), false, DoorStarts},
		{compose("stop", "-t"), false, DoorStarts},
		{compose("stop", "--timeout"), false, DoorStarts},
		{compose("down", "-v", "-t"), false, DoorStarts},
		{compose("down", "--timeout"), false, DoorStarts},
		{compose("stop"), true, DoorStarts},
		{compose("down", "-v"), true, DoorStarts},
		{compose("rm", "-s"), true, DoorStarts},
		{compose("rm", "-f", "-s"), true, DoorStarts},
		{compose("rm", "-fs"), true, DoorStarts},
		{compose("rm", "-fsv"), true, DoorStarts},
		{compose("kill"), false, DoorStops},
		{compose("kill"), true, DoorStops},
		{compose("rm", "-f"), true, DoorStops},
		{compose("rm", "-s"), false, DoorStops},
		{compose("stop"), false, DoorStops},
		{compose("down", "-v", "--remove-orphans"), false, DoorStops},
	} {
		var facts []string
		if c.hook {
			facts = append(facts, DoorPreStop)
		}
		if g := DoorGateOf(c.l, facts...); g != c.gate {
			t.Errorf("compose %s %v (a pre_stop hook %v) gated %v, want %v", c.l.Verb, c.l.Flags, c.hook, g, c.gate)
		}
	}
}
