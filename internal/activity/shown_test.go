package activity

import (
	"bytes"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// Every field of Line is either shown to a project user's read or never shown: a field added
// later is shown to no one until it is put on one list, and none is on both. What the admin's
// session claims is a field shown, left out of the admin's lines alone.
func TestEveryFieldIsShownOrNot(t *testing.T) {
	t.Parallel()
	ty := reflect.TypeFor[Line]()
	for i := range ty.NumField() {
		key := JSONKey(ty.Field(i))
		if slices.Contains(shownFields, key) == slices.Contains(hiddenFields, key) {
			t.Errorf("Line.%s (%q) is shown and hidden both, or neither", ty.Field(i).Name, key)
		}
	}
	if len(shownFields)+len(hiddenFields) != ty.NumField() {
		t.Errorf("%d fields listed for %d: a name on a list is no field", len(shownFields)+len(hiddenFields), ty.NumField())
	}
	for _, key := range adminsClaims {
		if !slices.Contains(shownFields, key) {
			t.Errorf("%q, one of the admin's claims, is no field shown", key)
		}
	}
}

// A project user's read shows only its project's lines, by its id: never another project's,
// the server's, a former tenant's under the same login, or any line with an empty id asked; a
// kind this devopsy does not know none. Each is built anew: a wait's held words and a key's
// comment never shown, the admin's session claims and process left out of the admin's lines
// about the user and kept on the user's own, its words built again from what is shown.
func TestShownToItsProjectAlone(t *testing.T) {
	t.Parallel()
	const id, other = "0123456789abcdef", "fedcba9876543210"
	exit := 1
	for _, c := range []struct {
		why  string
		line Line
		ok   bool
		want func(Line) bool
	}{
		{"its own fact", Line{T: "2026-12-01T10:00:00.000Z", As: "devopsy-shop", Project: id, Op: "1764597611.000001", Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "up", User: "devopsy", Pid: 7, Boot: "b"}, true,
			func(l Line) bool {
				return l.Verb == "up" && l.Pid == 7 && l.Op == "1764597611.000001" && l.User == "devopsy" && l.Msg != ""
			}},
		{"its own claim, its session's claims kept", Line{T: "2026-12-01T10:00:00.000Z", As: "devopsy-shop", Project: id, Claim: true, Kind: KindRelease, Phase: PhaseStart, Env: "shop/prod", By: "ci@example.com", Run: "https://ci.example.com/1", From: "203.0.113.1 5000", Pid: 9}, true,
			func(l Line) bool {
				return l.Claim && l.By == "ci@example.com" && l.Run != "" && l.From != "" && l.Pid == 9
			}},
		{"the admin's line about it, its session's claims gone", Line{T: "2026-12-01T10:00:00.000Z", Project: id, For: "shop", Kind: KindSSHKeyAdded, Phase: PhaseEnd, Result: ResultOK, Key: "SHA256:abc", Comment: "someone@example.com", By: "admin@example.com", Run: "https://ci.example.com/2", From: "198.51.100.1 22", Pid: 11, User: "devopsy"}, true,
			func(l Line) bool {
				return l.Key == "SHA256:abc" && l.Comment == "" && l.By == "" && l.Run == "" && l.From == "" && l.Pid == 0 && !strings.Contains(l.Msg, "someone")
			}},
		{"a wait given up, its held words gone from its words too", Line{T: "2026-12-01T10:00:00.000Z", As: "devopsy-shop", Project: id, Kind: KindLockGaveUp, Phase: PhaseNote, Lock: LockImages, Held: "a release of blog/prod since 10:00", Asked: "--release"}, true,
			func(l Line) bool {
				return l.Held == "" && !strings.Contains(l.Msg, "blog") && strings.Contains(l.Msg, "images")
			}},
		{"stored words never shown", Line{T: "2026-12-01T10:00:00.000Z", As: "devopsy-shop", Project: id, Kind: KindSwitch, Phase: PhaseNote, Env: "shop/prod", Release: "20261201120000", Exit: &exit, Msg: "the admin's secret words"}, true,
			func(l Line) bool {
				return !strings.Contains(l.Msg, "secret") && strings.Contains(l.Msg, "20261201120000")
			}},
		{"another project's", Line{T: "2026-12-01T10:00:00.000Z", As: "devopsy-blog", Project: other, Kind: KindCompose, Phase: PhaseExec, Env: "blog/prod"}, false, nil},
		{"a former tenant's, its login the same", Line{T: "2026-12-01T10:00:00.000Z", As: "devopsy-shop", Project: other, Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod"}, false, nil},
		{"the server's, naming the project", Line{T: "2026-12-01T10:00:00.000Z", Kind: KindShutdown, Phase: PhaseEnd, Result: ResultOK, Changed: []string{"shop"}}, false, nil},
		{"the admin's about it by name alone", Line{T: "2026-12-01T10:00:00.000Z", For: "shop", Kind: KindProjectUserAdd, Phase: PhaseStart}, false, nil},
		{"a kind this devopsy does not know", Line{T: "2026-12-01T10:00:00.000Z", As: "devopsy-shop", Project: id, Kind: "from-a-later-version", Phase: PhaseNote, Msg: "anything"}, false, nil},
	} {
		b, ok := ShownTo(c.line, id)
		if ok != c.ok {
			t.Errorf("%s: shown %v, want %v", c.why, ok, c.ok)
			continue
		}
		if !ok {
			continue
		}
		var l Line
		if err := json.Unmarshal(b, &l); err != nil || !c.want(l) || l.T != c.line.T || bytes.HasSuffix(b, []byte{'\n'}) {
			t.Errorf("%s: shown %s (%v)", c.why, b, err)
		}
	}
	if _, ok := ShownTo(Line{T: "2026-12-01T10:00:00.000Z", Kind: KindShutdown, Phase: PhaseEnd, Result: ResultOK}, ""); ok {
		t.Error("an empty id shows the server's line")
	}
	// A count not yet written, as a line is.
	p := Pending{State: PendingSoFar, Line: Line{As: "devopsy-shop", Project: id, Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "exec", Count: 3, Hour: "2026-12-01T10:00:00Z", Pid: 5}}
	if line, ok := ShownPending(p, id); !ok || Parse(line).Pending != PendingSoFar || Parse(line).Line.Count != 3 {
		t.Errorf("a pending count shown: %q %v", line, ok)
	}
	if _, ok := ShownPending(p, other); ok {
		t.Error("another project's pending count shown")
	}
}
