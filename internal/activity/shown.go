package activity

import (
	"bytes"
	"slices"
	"time"
)

// A project user reads the log through the door (--door activity-read): its own project's lines
// alone, by its id, each built anew from the fields it is shown (ShownTo), never as stored.

// shownFields are the fields of a line a project user's read shows (ShownTo), by JSON key;
// TestEveryFieldIsShownOrNot fails a field of Line in neither this list nor hiddenFields, so a
// field added later is shown to no one until someone says it may be.
var shownFields = []string{"t", "as", "project", "claim", "op", "kind", "phase", "result", "step", "exit", "step_exit", "at",
	"env", "release", "snapshot", "service", "parent", "child", "mark", "took", "v", "was", "commit", "branch", "dirty",
	"mode", "role", "prev", "down", "downmore", "changed", "more", "same", "same_more", "verb", "command", "redirected",
	"interactive", "tty", "port", "what", "shown", "key", "restricted", "line", "for", "lock", "asked", "code", "freed",
	"left", "count", "hour", "last", "flags", "image", "digest", "capped", "user", "by", "from", "run", "pid", "boot"}

// hiddenFields are the fields a project user's read never shows: a wait's own words (held),
// which name what held it, another environment's holder among them; a key's comment, often a
// person's address, which a leaked key's holder would read for the whole team; and the words
// (msg), built again from the fields shown, since the stored ones hold the words of fields left
// out.
var hiddenFields = []string{"held", "comment", "msg"}

// adminsClaims are the fields of what the admin's session claims (who runs it, from where, its
// CI run) and its process: shown on a project user's own lines (its as), left out of the deploy
// user's lines about it.
var adminsClaims = []string{"by", "from", "run", "pid"}

// ShownTo is l, a line of the log, as the read of the project whose id is id shows it: only where
// its project is id (never by as, for or an env's first part, which a project user made anew
// under a former tenant's name shares; an empty id matches nothing, as it would every line of
// the server's) and its kind is one this devopsy knows (nothing vouches for another's words);
// built anew from the fields shown (shownFields), what the admin's session claims left out of a
// line with no as (adminsClaims), its words built again from them (Encode); false for a line it
// does not show.
func ShownTo(l Line, id string) ([]byte, bool) {
	s, ok := shownLine(l, id)
	if !ok {
		return nil, false
	}
	// Its time is its own: a line of the log always has one.
	b, err := Encode(s, time.Time{}, MaxLine)
	if err != nil {
		return nil, false
	}
	return bytes.TrimSuffix(b, []byte{'\n'}), true
}

// ShownPending is p, a count not yet written of the project whose id is id, as its read shows it
// (PendingLine), built as ShownTo builds a line; false for one it does not show.
func ShownPending(p Pending, id string) (string, bool) {
	s, ok := shownLine(p.Line, id)
	if !ok {
		return "", false
	}
	return PendingLine(Pending{State: p.State, Line: s}), true
}

// shownLine is l with the fields ShownTo shows alone, no words; false for a line it does not
// show.
func shownLine(l Line, id string) (Line, bool) {
	if id == "" || l.Project != id {
		return Line{}, false
	}
	if _, ok := KindOf(l.Kind); !ok {
		return Line{}, false
	}
	var s Line
	src, dst := fieldsOf(&l), fieldsOf(&s)
	for _, name := range shownFields {
		if l.As == "" && slices.Contains(adminsClaims, name) {
			continue
		}
		dst[name].Set(src[name])
	}
	return s, true
}
