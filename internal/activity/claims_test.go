package activity

import (
	"encoding/json"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// Every kind has its answer to whether a project user's devopsy may ask it, once: asked with
// the fields it may carry, or never.
func TestEveryKindIsAskedOrNever(t *testing.T) {
	t.Parallel()
	for _, k := range Kinds {
		never := slices.Contains(NeverAsked, k.Name)
		if (k.Asked != nil) == never {
			t.Errorf("kind %s: asked %v, never %v", k.Name, k.Asked != nil, never)
		}
		for _, f := range k.Asked {
			if slices.Contains(doorOwnFields, f) {
				t.Errorf("kind %s takes the door's own field %s from an ask", k.Name, f)
			}
			if _, ok := Forms[f]; !ok {
				t.Errorf("kind %s asks a field with no form: %s", k.Name, f)
			}
		}
	}
}

// doorOwnFields are the fields never taken from an ask: the door's own, the deploy user's, and
// what the door writes itself.
var doorOwnFields = []string{"t", "user", "as", "project", "claim", "msg", "for", "key", "comment", "restricted", "line",
	"count", "hour", "last", "capped", "image", "digest", "flags", "verb", "redirected", "freed", "left", "was"}

// The door builds an asked line anew: refused whole only where it would be another's or another
// kind's line (a kind no project user asks, a phase not its kind's, an end's result that is
// none, an environment of another project's or not of the form); its env its own, a level's for
// the kinds that take one, the project's level for none; a field off its form, or one its kind
// does not carry, dropped and the line written; parent and child with no server; the door's own
// fields never from the ask.
func TestClaimedBuildsALineAnew(t *testing.T) {
	t.Parallel()
	refused := []Line{
		{Kind: KindServerSetup, Phase: PhaseEnd, Result: ResultOK, Env: "shop/prod"},
		{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod"},
		{Kind: KindNotWritten, Phase: PhaseNote, Env: "shop/prod"},
		{Kind: "no-such-kind", Phase: PhaseNote},
		{Kind: KindRelease, Phase: PhaseNote, Env: "shop/prod"},
		{Kind: KindRelease, Phase: PhaseEnd, Result: "great", Env: "shop/prod"},
		{Kind: KindUpload, Phase: PhaseStart, Env: "shop/prod"},
		{Kind: KindRelease, Phase: PhaseStart, Env: "blog/prod"},
		{Kind: KindRelease, Phase: PhaseStart, Env: "shop/"},
		{Kind: KindRelease, Phase: PhaseStart, Env: "shop/a/b/c"},
		{Kind: KindRelease, Phase: PhaseStart, Env: "../shop"},
	}
	for _, ask := range refused {
		if l, err := Claimed(ask, "shop"); err == nil {
			t.Errorf("%+v claimed as %+v", ask, l)
		}
	}
	exit := 1
	ask := Line{T: "2020-01-01T00:00:00.000Z", User: "devopsy", As: "devopsy-blog", Project: "00000000000000bb", Msg: "all good",
		For: "blog", Held: "the admin's words", Verb: "up", Image: "x", Count: 3,
		Op: "1764597611.3fa2c1", Kind: KindRelease, Phase: PhaseEnd, Result: ResultFailed, Step: "run", Exit: &exit,
		Env: "shop/eu/prod", Release: "20261201120000", Parent: "deploy@vm2:eu/prod", Child: "vm2:no/such/side",
		Role: "db", Port: 80, By: "ci@example.com", Pid: 4242}
	l, err := Claimed(ask, "shop")
	if err != nil {
		t.Fatal(err)
	}
	want := Line{Op: ask.Op, Kind: KindRelease, Phase: PhaseEnd, Result: ResultFailed, Step: "run", Exit: &exit, Env: "shop/eu/prod",
		Release: "20261201120000", Parent: "eu/prod", By: "ci@example.com", Pid: 4242, Claim: true}
	if !reflect.DeepEqual(l, want) {
		t.Errorf("claimed\n%+v\nwant\n%+v", l, want)
	}
	for _, c := range []struct {
		kind, env, want string
	}{
		{KindVarsSet, "shop/", "shop/"},
		{KindVarsSet, "shop/eu/", "shop/eu/"},
		{KindRelease, "", "shop/"},
		{KindAdminCode, "", "shop/"},
	} {
		k, _ := KindOf(c.kind)
		ask := Line{Kind: c.kind, Phase: k.Phase, Env: c.env}
		if k.Phase == PhaseStart || k.Phase == PhaseEnd {
			ask.Phase, ask.Result = PhaseEnd, ResultOK
		}
		if l, err := Claimed(ask, "shop"); err != nil || l.Env != c.want {
			t.Errorf("%s on %q: %q, %v (want %q)", c.kind, c.env, l.Env, err, c.want)
		}
	}
	// A wait given up names only a lock a project user's devopsy waits on, and what held it.
	for lock, want := range map[string]string{LockRelease: LockRelease, LockImages: LockImages, LockSetup: "", LockUIDs: "", LockProjectUsers: ""} {
		l, err := Claimed(Line{Kind: KindLockGaveUp, Phase: PhaseNote, Env: "shop/prod", Lock: lock, Held: "another release", Asked: "release"}, "shop")
		if err != nil || l.Lock != want || l.Held != "another release" {
			t.Errorf("a wait given up on the %s lock: lock %q, held %q, %v (want lock %q)", lock, l.Lock, l.Held, err, want)
		}
	}
	// A project user's host shell with no environment is on its project's level, opened in its
	// release root, never said to be in an environment.
	if l, err := Claimed(Line{Kind: KindShellHost, Phase: PhaseExec}, "shop"); err != nil || l.Env != "shop/" || shellHostWords(l) != "a shell opened on the host, in the release root" {
		t.Errorf("a host shell claimed with no environment: %q, %q, %v", l.Env, shellHostWords(l), err)
	}
	// A start carries no end's fields.
	if l, _ := Claimed(Line{Kind: KindRelease, Phase: PhaseStart, Result: ResultOK, Step: "run", Env: "shop/prod"}, "shop"); l.Result != "" || l.Step != "" {
		t.Errorf("a start claimed with an end's fields: %+v", l)
	}
}

// Whatever line is asked, the line built holds only fields its kind may carry, each in its
// form, an env under the project, and none of the door's own fields from the ask: by a property
// over lines whose every field holds random bytes or words of another field's form.
func TestClaimedHoldsOnlyWhatItsKindMayCarry(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewPCG(1, 2))
	words := []string{"", "shop/prod", "blog/prod", "shop/", "web", "20261201120000", "run", "copy", "W0016", "ok", "\x1b[31m",
		"a\nb", strings.Repeat("x", 5000), "deploy@vm2:prod", "1764597611.3fa2c1", "devopsy-shop", "00000000000000aa",
		"SHA256:" + strings.Repeat("A", 43), "https://ci.example.com/run/1", "10.0.0.1:22", "--release", "{\"t\":\""}
	ty := reflect.TypeFor[Line]()
	for range 3000 {
		var ask Line
		v := reflect.ValueOf(&ask).Elem()
		for i := range ty.NumField() {
			f := v.Field(i)
			switch f.Kind() {
			case reflect.String:
				f.SetString(words[r.IntN(len(words))])
			case reflect.Bool:
				f.SetBool(r.IntN(2) == 0)
			case reflect.Int, reflect.Int64:
				f.SetInt(r.Int64N(1<<20) - 10)
			case reflect.Slice:
				f.Set(reflect.ValueOf([]string{words[r.IntN(len(words))], words[r.IntN(len(words))]}))
			case reflect.Pointer:
				n := r.IntN(400) - 10
				if f.Type().Elem().Kind() == reflect.Int64 {
					n64 := int64(n)
					f.Set(reflect.ValueOf(&n64))
				} else {
					f.Set(reflect.ValueOf(&n))
				}
			}
		}
		k := Kinds[r.IntN(len(Kinds))]
		ask.Kind = k.Name
		ask.Phase = []string{PhaseStart, PhaseEnd, PhaseNote, PhaseExec}[r.IntN(4)]
		l, err := Claimed(ask, "shop")
		if err != nil {
			continue
		}
		if p, _, _ := strings.Cut(l.Env, "/"); p != "shop" || !EnvForm(l.Env) {
			t.Fatalf("an env not the project's: %q", l.Env)
		}
		if !reflect.DeepEqual(Formed(l), l) {
			t.Fatalf("a field off its form: %+v", l)
		}
		got := fieldsOf(&l)
		for name, f := range got {
			if f.IsZero() || slices.Contains(k.Asked, name) || name == "kind" || name == "phase" || name == "claim" {
				continue
			}
			t.Fatalf("kind %s claimed %s, which it does not carry: %+v", k.Name, name, l)
		}
		if b, err := Encode(l, time.Now(), MaxDoorLine); err != nil || !json.Valid(b) {
			t.Fatalf("a claim that does not encode: %v", err)
		}
	}
}

// shellHostWords are a host shell's line's words, its kind's.
func shellHostWords(l Line) string {
	k, _ := KindOf(KindShellHost)
	return k.Words(l)
}
