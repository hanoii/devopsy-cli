package activity

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// m3Whos are the two project users the review's property runs turns for.
var m3Whos = []DoorWho{{As: "devopsy-shop", Project: "00000000000000aa"}, {As: "devopsy-blog", Project: "00000000000000bb"}}

// m3Logs are the lines of every generation of the log at path, the rotated ones first: path's
// own, path.1, and the older ones a test's rotation kept as path.old.<n>.
func m3Logs(t *testing.T, path string) []Line {
	t.Helper()
	old, _ := filepath.Glob(path + ".old.*")
	var ls []Line
	for _, p := range append(old, path+".1", path) {
		ls = append(ls, logLinesAt(t, p)...)
	}
	return ls
}

// Whatever a project's turns meet, in whatever order (a door ended after any step of its turn, a
// log that takes no write, a state's second write refused, a rotation between two turns, between
// a turn's state and its write, or between its open and its write, a mark left by a wait that ran
// out, a flush of any size, hours going by), with each project having a turn between two
// rotations (two with none are 108's accepted double write): no cap key and no total holds more
// lines in an hour than its cap; every line a turn that went through wrote is in the log once;
// every count a turn made is written once, its hour's counts adding up to the turns counted in
// it; every count's line stands behind a line of its key, or its not-written line, in its hour;
// and once the faults are gone and the hour over, two flushes leave every state owing nothing.
func TestReview3MythosTurnsHoldThroughFaults(t *testing.T) {
	t.Parallel()
	caps := DoorCaps{Total: 12, Cap: 4, Keys: 3}
	start := time.Now().UTC().Truncate(time.Hour).Add(-72 * time.Hour)
	for seed := range uint64(45) {
		if msg := m3TurnsThroughFaults(t, seed, caps, start); msg != "" {
			t.Fatalf("seed %d: %s", seed, msg)
		}
	}
}

// m3TurnsThroughFaults runs one seed of TestReview3MythosTurnsHoldThroughFaults, and says what
// did not hold, "" for nothing.
func m3TurnsThroughFaults(t *testing.T, seed uint64, caps DoorCaps, start time.Time) string {
	t.Helper()
	r := rand.New(rand.NewPCG(seed, 7))
	g, _ := doorTestLog(t)
	root := filepath.Join(filepath.Dir(g.Path), "turns")
	stateOf := func(who DoorWho) string { return filepath.Join(root, who.Project, "state") }
	clock := start
	end := ""
	var atStep func(step string)
	g.test = &turnHooks{clock: func() time.Time { return clock }, noSync: true, endAt: func(step string) bool {
		if atStep != nil {
			atStep(step)
		}
		return step == end
	}}
	// Every generation kept, for the checks: path.1 the last, as logrotate leaves it.
	generation := 0
	turned := map[string]bool{m3Whos[0].Project: true, m3Whos[1].Project: true}
	rotatedInTurn := false
	rotate := func() {
		if _, err := os.Stat(g.Path + ".1"); err == nil {
			_ = os.Rename(g.Path+".1", g.Path+".old."+fmt.Sprintf("%04d", generation))
		}
		_ = os.Rename(g.Path, g.Path+".1")
		_ = os.WriteFile(g.Path, nil, 0o600)
		generation++
		for p := range turned {
			turned[p] = false
		}
		rotatedInTurn = true
	}
	mayRotate := func() bool { return turned[m3Whos[0].Project] && turned[m3Whos[1].Project] }
	type through struct {
		l    Line
		fate Fate
		hour string
	}
	var went []through
	counted := map[string]int{}
	marked := 0
	// Dense hours reach the caps and the over keys, sparse ones cross more hours.
	pace := []int{20, 60, 300}[seed%3]
	for i := range 120 {
		clock = clock.Add(time.Duration(r.IntN(pace)) * time.Second)
		who := m3Whos[r.IntN(2)]
		hour := clock.UTC().Format(HourFormat)
		state := stateOf(who)
		if r.IntN(20) == 0 && mayRotate() {
			rotate()
		}
		if r.IntN(10) == 0 {
			_ = os.MkdirAll(filepath.Dir(state), 0o700)
			_ = os.WriteFile(filepath.Join(filepath.Dir(state), DoorGaveUp), nil, 0o600)
		}
		if hasMark(filepath.Dir(state)) {
			marked++
		}
		var l *Line
		if r.IntN(5) > 0 {
			l = &Line{As: who.As, Project: who.Project, Pid: i + 1, Env: who.Project + "/e" + strconv.Itoa(r.IntN(2))}
			switch r.IntN(6) {
			case 0:
				l.Kind, l.Phase, l.Verb = KindCompose, PhaseExec, "up"
			case 1:
				l.Kind, l.Phase, l.Verb, l.Service = KindCompose, PhaseExec, "exec", []string{"web", "db"}[r.IntN(2)]
			case 2:
				l.Kind, l.Phase, l.Asked = KindDoorRefused, PhaseNote, "up"
			case 3:
				l.Kind, l.Phase, l.What = KindDoorRequest, PhaseExec, []string{DoorRemoved, DoorVolumeMade}[r.IntN(2)]
			case 4:
				l.Kind, l.Phase, l.Image = KindImageFetch, PhaseNote, "registry.example.com/shop/web:"+strconv.Itoa(i)
			default:
				l.Kind, l.Phase, l.Key = KindSyncKeyAdded, PhaseEnd, "SHA256:k"+strconv.Itoa(i)
			}
		}
		end = [...]string{"", "", "", "", "", "", "state", "open", "cut", "written", "append"}[r.IntN(11)]
		// A log that takes no write, while it holds lines: an empty one the door cannot open
		// reads as a rotation's new log, waited for (rotationGap).
		unwritable := false
		if fi, err := os.Stat(g.Path); err == nil && fi.Size() > 0 {
			unwritable = r.IntN(8) == 0
		}
		secondRefused := r.IntN(10) == 0
		rotateAt := ""
		if r.IntN(15) == 0 && mayRotate() {
			rotateAt = []string{"state", "open"}[r.IntN(2)]
		}
		rotatedInTurn = false
		atStep = func(step string) {
			if step == rotateAt {
				rotate()
			}
			if step == "written" && secondRefused {
				_ = os.Chmod(filepath.Dir(state), 0o500)
			}
		}
		if unwritable {
			_ = os.Chmod(g.Path, 0o400)
		}
		flush := []int{0, 1, 2, DoorFlushMax}[r.IntN(4)]
		gaveUp := DoorGaveUpLine(who)
		gaveUp.Env = who.Project + "/"
		fate, err := g.DoorTurn(state, who, caps, l, gaveUp, flush, func() {})
		atStep = nil
		_ = os.Chmod(g.Path, 0o600)
		_ = os.Chmod(filepath.Dir(state), 0o700)
		if !rotatedInTurn {
			turned[who.Project] = true
		}
		if l == nil {
			continue
		}
		if fate == FateCounted {
			counted[who.Project+" "+hour]++
		}
		if err == nil && end == "" {
			went = append(went, through{*l, fate, hour})
		}
	}
	// The faults gone and the hour over for every count: two flushes' turns of each project, the
	// first writing what is owed, the second finding nothing left.
	end, atStep = "", nil
	clock = clock.Add(2 * time.Hour)
	for range 2 {
		for _, who := range m3Whos {
			if _, err := g.DoorTurn(stateOf(who), who, caps, nil, DoorGaveUpLine(who), 0, func() {}); err != nil {
				return "a last flush's turn: " + err.Error()
			}
		}
	}
	for _, who := range m3Whos {
		if st := ReadDoorState(stateOf(who)); !st.Empty() || len(st.Owed) > 0 {
			return fmt.Sprintf("%s still owes after its last flushes: %d owed, %d counted", who.As, len(st.Owed), len(st.Counts))
		}
		if hasMark(filepath.Dir(stateOf(who))) {
			return who.As + "'s mark outlived its last flushes"
		}
	}
	ls := m3Logs(t, g.Path)
	type hourKey struct{ project, hour, key string }
	spent, totals := map[hourKey]int{}, map[hourKey]int{}
	firsts := map[hourKey]bool{}
	pids := map[int]int{}
	paid := map[string]int{}
	names := map[string]bool{}
	var counts []Line
	marksCounted := 0
	for _, l := range ls {
		if l.Count > 0 {
			name := l.Project + " " + owedName(l)
			if names[name] {
				return "a count written twice with a read reaching the first: " + name
			}
			names[name] = true
			counts = append(counts, l)
			// A mark's line counted is its turn's, not the turn's own line's.
			if l.Kind == KindLockGaveUp || l.Kind == KindNotWritten && l.Capped == KindLockGaveUp {
				marksCounted += l.Count
				continue
			}
			paid[l.Project+" "+l.Hour] += l.Count
			continue
		}
		when, _ := l.When()
		h := when.UTC().Format(HourFormat)
		if l.Kind == KindNotWritten {
			k, _ := countedKey(l)
			firsts[hourKey{l.Project, h, countKey(k)}] = true
			continue
		}
		pids[l.Pid]++
		// A sync's key has a total and no cap key.
		if sortOf(l) != SortKeys {
			spent[hourKey{l.Project, h, capKey(l)}]++
		}
		totals[hourKey{l.Project, h, sortOf(l)}]++
		if k, ok := doorKey(l); ok {
			firsts[hourKey{l.Project, h, countKey(k)}] = true
		}
	}
	for k, n := range spent {
		if n > caps.Cap {
			return fmt.Sprintf("%d lines of one cap key in an hour, past %d: %+v", n, caps.Cap, k)
		}
	}
	for k, n := range totals {
		if max := map[string]int{SortFacts: caps.Total, SortKeys: caps.Keys, SortClaims: caps.Total}[k.key]; n > max {
			return fmt.Sprintf("%d lines of %s in an hour, past %d: %+v", n, k.key, max, k)
		}
	}
	for name, n := range counted {
		if paid[name] != n {
			return fmt.Sprintf("%s: %d lines counted by its turns, %d in its counts' lines", name, n, paid[name])
		}
	}
	for name, n := range paid {
		if counted[name] != n {
			return fmt.Sprintf("%s: %d in its counts' lines, %d counted by its turns", name, n, counted[name])
		}
	}
	if marksCounted > marked {
		return fmt.Sprintf("%d marks' lines counted, of %d turns that found a mark", marksCounted, marked)
	}
	for _, l := range counts {
		key := l
		key.T, key.Count, key.Hour, key.Last, key.Msg = "", 0, "", "", ""
		if !firsts[hourKey{l.Project, l.Hour, countKey(key)}] {
			return fmt.Sprintf("a count's line with no line of its key in its hour: %+v", l)
		}
	}
	for _, d := range went {
		switch d.fate {
		case FateWritten:
			if pids[d.l.Pid] != 1 {
				return fmt.Sprintf("a line a turn that went through wrote is in the log %d times: %+v", pids[d.l.Pid], d.l)
			}
		case FateOver:
			found := false
			for k := range firsts {
				var key Line
				if k.project == d.l.Project && k.hour == d.hour && json.Unmarshal([]byte(k.key), &key) == nil && key.Kind == KindNotWritten && key.Capped == d.l.Kind {
					found = true
				}
			}
			if !found {
				return fmt.Sprintf("a line over its cap with no not-written line in its hour: %+v", d.l)
			}
		}
	}
	return ""
}

// m3Lock takes the lock of the project whose state is state as a door takes it (its own open and
// flock), tried once: the lock, or nil where another holds it.
func m3Lock(t *testing.T, state string) *os.File {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(state), 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(filepath.Dir(state), "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil
	}
	return f
}

// BUG (review 3, Mythos): a turn ends its project's sign, and the server's count of lines not
// taken, after it let the project's lock go (DoorTurn: letGo, the sync, then the two removes),
// so the project's next turn runs whole in between. Where that next turn's line is not taken (the
// disk filled by the first turn's write, the log no longer the door's to open), it leaves the
// sign and counts its line, and the first turn then removes both: a start refused with W0016,
// or a stop let through with no line (104), and nothing left that says so. The sign of a line
// not taken is ended by a turn that ran before it.
func TestReview3MythosASignOutlivesTheEndOfATurnBeforeIts(t *testing.T) {
	t.Parallel()
	g, state := doorTestLog(t)
	who := m3Whos[0]
	caps := DoorCapsOf(0)
	up := Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "up", As: who.As, Project: who.Project}
	stop := Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "stop", As: who.As, Project: who.Project}
	var next error
	ran := false
	// The first turn's lock is let go, its line written and checked: before it ends its sign, the
	// project's next request has its turn, under the lock, on a log that takes no write any more.
	g.test = &turnHooks{noSync: true, endAt: func(step string) bool {
		if step != "append" {
			return false
		}
		lock := m3Lock(t, state)
		if lock == nil {
			// Still under the first turn's lock: the order this test asks for.
			return false
		}
		defer lock.Close()
		if err := os.Chmod(g.Path, 0o400); err != nil {
			t.Error(err)
		}
		second := Log{Path: g.Path, Unwritten: g.Unwritten, Max: g.Max, test: &turnHooks{noSync: true}}
		_, next = second.DoorTurn(state, who, caps, &stop, DoorGaveUpLine(who), DoorFlushMax, func() {})
		ran = true
		return false
	}}
	lock := m3Lock(t, state)
	if lock == nil {
		t.Fatal("the test's own lock")
	}
	if _, err := g.DoorTurn(state, who, caps, &up, DoorGaveUpLine(who), DoorFlushMax, func() { lock.Close() }); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(g.Path, 0o600) })
	if !ran {
		// The sign ended under the lock: no turn runs in between, and none is undone.
		return
	}
	if next == nil {
		t.Fatal("the next turn's line was taken by a log it cannot open")
	}
	if _, err := os.Lstat(doorSignOf(state)); err != nil {
		t.Errorf("the sign of a line the log did not take is gone, ended by the turn before it: %v", err)
	}
}

// m3Hostile is a string a caller chose for a field no site holds to a form (a release
// directory's name, a service's name in its own file, an image's reference): of any length up
// to max, of bytes JSON writes as they are, as two or as six each, invalid UTF-8 among them, and
// the bytes every line of the log starts with.
func m3Hostile(r *rand.Rand, max int) string {
	alphabets := []string{"abcdefghijklmnopqrstuvwxyz0123456789-", "<>&", "\x00\x01\x1b\x7f", "\xff\xfe\xc0", "\"\\", "\u2028\u2029\u00e9\u4e16", `{"t":"`, " ,;:\n\t"}
	a := alphabets[r.IntN(len(alphabets))]
	n := min(max, []int{1, 14, 120, 255, max, r.IntN(max + 1)}[r.IntN(6)])
	b := make([]byte, 0, n)
	for len(b) < n {
		if a == `{"t":"` {
			b = append(b, a...)
			continue
		}
		b = append(b, a[r.IntN(len(a))])
	}
	return string(b[:n])
}

// Whatever a caller puts in the fields a line takes from it at any length (a release's
// directory's name, a service's name, an image's reference, the names a word acts on), through
// hours and flushes: every turn goes through; every row of the log is one line that parses,
// within the door's cap, with whose it is; a count is written once, never again at a later turn,
// its hour's counts adding up to the turns counted in it; and the states end owing nothing.
func TestReview3MythosHostileFieldsLeaveTurnsWhole(t *testing.T) {
	t.Parallel()
	caps := DoorCaps{Total: 30, Cap: 10, Keys: 3}
	start := time.Now().UTC().Truncate(time.Hour).Add(-72 * time.Hour)
	for seed := range uint64(21) {
		if msg := m3HostileTurns(t, seed, caps, start); msg != "" {
			t.Fatalf("seed %d: %s", seed, msg)
		}
	}
}

// m3HostileTurns runs one seed of TestReview3MythosHostileFieldsLeaveTurnsWhole, and says what
// did not hold, "" for nothing.
func m3HostileTurns(t *testing.T, seed uint64, caps DoorCaps, start time.Time) string {
	t.Helper()
	r := rand.New(rand.NewPCG(seed, 11))
	g, _ := doorTestLog(t)
	root := filepath.Join(filepath.Dir(g.Path), "turns")
	clock := start
	g.test = &turnHooks{clock: func() time.Time { return clock }, noSync: true}
	who := m3Whos[0]
	state := filepath.Join(root, who.Project, "state")
	// A few values a caller repeats, so that keys meet again within an hour: of any bytes, or
	// of lengths that land a line within a count's fields of the door's cap, where a key's
	// count's line stops holding its key (doorKey). An environment's names are held to their
	// form where they are claimed (uids.NameRe), so only their length is a caller's.
	releases := []string{"20261019214911", m3Hostile(r, 255)}
	services := []string{"web", m3Hostile(r, 2000)}
	envs := []string{"prod", strings.Repeat("e", 150+r.IntN(47))}
	if seed%2 == 0 {
		releases[1], services[1] = strings.Repeat("r", r.IntN(256)), strings.Repeat("s", 300+r.IntN(400))
	}
	counted := map[string]int{}
	for i := range 150 {
		clock = clock.Add(time.Duration(r.IntN(60)) * time.Second)
		l := Line{As: who.As, Project: who.Project, Pid: i + 1, Env: DoorEnv("shop/" + envs[r.IntN(len(envs))]), User: "deploy"}
		// A client hands an op or none, and a server reads a boot id or none: a line with
		// neither is shorter than its count's line, which has neither either.
		if r.IntN(2) == 0 {
			l.Op, l.Boot = "1764597611.3fa2c1", "0b0b0b0b-0b0b-0b0b-0b0b-0b0b0b0b0b0b"
		}
		switch r.IntN(4) {
		case 0:
			l.Kind, l.Phase, l.Verb, l.Flags = KindCompose, PhaseExec, "up", []string{"-d", "--wait"}
			l.SetChanged([]string{services[r.IntN(len(services))], services[r.IntN(len(services))]})
			l.Release = releases[r.IntN(len(releases))]
		case 1, 2:
			l.Kind, l.Phase, l.Verb, l.Service, l.Release = KindCompose, PhaseExec, []string{"exec", "run"}[r.IntN(2)], services[r.IntN(len(services))], releases[r.IntN(len(releases))]
			l.TTY = r.IntN(2) == 0
		default:
			l.Kind, l.Phase, l.Image, l.Digest = KindImageFetch, PhaseNote, m3Hostile(r, 3000), "sha256:"+m3Hostile(r, 64)
		}
		fate, err := g.DoorTurn(state, who, caps, &l, DoorGaveUpLine(who), []int{1, DoorFlushMax}[r.IntN(2)], func() {})
		if err != nil {
			return fmt.Sprintf("a turn of %+v: %v", l, err)
		}
		if fate == FateCounted {
			counted[clock.UTC().Format(HourFormat)]++
		}
	}
	clock = clock.Add(2 * time.Hour)
	for range 2 {
		if _, err := g.DoorTurn(state, who, caps, nil, DoorGaveUpLine(who), 0, func() {}); err != nil {
			return fmt.Sprintf("a last flush's turn: %v", err)
		}
	}
	size := func() int64 {
		fi, err := os.Stat(g.Path)
		if err != nil {
			t.Fatal(err)
		}
		return fi.Size()
	}
	settled := size()
	// Later turns of another hour append their own lines and no count again.
	clock = clock.Add(time.Hour)
	for range 3 {
		if _, err := g.DoorTurn(state, who, caps, nil, DoorGaveUpLine(who), 0, func() {}); err != nil {
			return fmt.Sprintf("a later flush's turn: %v", err)
		}
	}
	if now := size(); now != settled {
		return fmt.Sprintf("the log grew by %d bytes at turns with nothing to write", now-settled)
	}
	if st := ReadDoorState(state); !st.Empty() || len(st.Owed) > 0 {
		return fmt.Sprintf("the state still owes %d and counts %d", len(st.Owed), len(st.Counts))
	}
	b, err := os.ReadFile(g.Path)
	if err != nil {
		t.Fatal(err)
	}
	paid := map[string]int{}
	names := map[string]bool{}
	for _, raw := range strings.Split(strings.TrimSuffix(string(b), "\n"), "\n") {
		var l Line
		if len(raw)+1 > MaxDoorLine || json.Unmarshal([]byte(raw), &l) != nil || !who.owns(l) || len(parseLogLine(raw)) != 1 {
			return fmt.Sprintf("a row of %d bytes that is no line of the project's within the cap: %q", len(raw)+1, raw)
		}
		if l.Count == 0 {
			continue
		}
		if name := owedName(l); names[name] {
			return fmt.Sprintf("a count written twice: %s", name)
		} else {
			names[name] = true
		}
		paid[l.Hour] += l.Count
	}
	for hour, n := range counted {
		if paid[hour] != n {
			return fmt.Sprintf("%s: %d lines counted by the turns, %d in the counts' lines", hour, n, paid[hour])
		}
	}
	return ""
}

// m3Fill appends n bytes or more of the deploy user's lines to the log at path, as its releases
// would have written them, each near a line's most (MaxLine).
func m3Fill(t *testing.T, path string, n int) {
	t.Helper()
	other := Line{T: Time(time.Now()), Kind: KindRelease, Phase: PhaseEnd, Env: "blog/prod", User: "deploy", Msg: strings.Repeat("x", MaxLine-200)}
	b, err := json.Marshal(other)
	if err != nil {
		t.Fatal(err)
	}
	b = append(b, '\n')
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for written := 0; written <= n; written += len(b) {
		if _, err := f.Write(b); err != nil {
			t.Fatal(err)
		}
	}
}

// BUG (review 3, Mythos): the turn that meets a rotation reads the new log from its start,
// 4 MiB at most, and leaves its next read there (readLog jumps to the log's end only where the
// state's last read was in the same file, which it is not on that turn), then appends at the
// log's end. Where others wrote more than 8 MiB to the new log before that turn, the next turn
// reads 4 MiB on from there, short of the project's own lines, and only then jumps to the end,
// past them: what the first turn after a rotation wrote is never read. Its line spends no place
// (a cap key takes a line past its cap), and a count it wrote with its door ended before its
// second state write is written again, with one rotation and not two (108's accepted case).
func TestReview3MythosAProjectsLinesAreReadPastARotationIntoABusyLog(t *testing.T) {
	t.Parallel()
	g, state := doorTestLog(t)
	who := m3Whos[0]
	caps := DoorCaps{Total: 100, Cap: 2, Keys: 10}
	up := Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "up", As: who.As, Project: who.Project}
	// One hour for the three turns, whenever the test runs.
	at := time.Now().UTC().Truncate(time.Hour).Add(-90 * time.Minute)
	g.test = &turnHooks{clock: func() time.Time { return at }, noSync: true}
	doorTurns(t, g, state, who, caps, up)
	rotateLog(t, g.Path)
	m3Fill(t, g.Path, 2*doorReadMax)
	// The cap's last line, the first turn since the rotation; the next is over the cap.
	if f := doorTurns(t, g, state, who, caps, up, up); f[0] != FateWritten || f[1] != FateOver {
		t.Errorf("a cap of 2 across a rotation into a log others filled: the second and third lines %v, want the cap's last written and the next over it", fateNames(f))
	}
	ups := 0
	for _, l := range append(logLinesAt(t, g.Path+".1"), logLinesAt(t, g.Path)...) {
		if who.owns(l) && l.Kind == KindCompose {
			ups++
		}
	}
	if ups > caps.Cap {
		t.Errorf("%d lines of one cap key in the hour, past its cap of %d", ups, caps.Cap)
	}
}

// The same read (TestReview3MythosAProjectsLinesAreReadPastARotationIntoABusyLog), for a count:
// a door ended after its write of an owed count's line, on the first turn since a rotation into
// a log others filled, has the count written again by the next turn, which never reads the first
// line. 108 accepts a count written twice only past an ended turn and two rotations.
func TestReview3MythosACountIsWrittenOncePastOneRotationIntoABusyLog(t *testing.T) {
	t.Parallel()
	g, _ := doorTestLog(t)
	who := m3Whos[0]
	state := owedCount(t, g, filepath.Join(filepath.Dir(g.Path), "turns"), who)
	rotateLog(t, g.Path)
	m3Fill(t, g.Path, 2*doorReadMax)
	// The door ended after its write, before its state's second write.
	if err := flushTurn(t, endedAt(g, "written"), state, who); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := flushTurn(t, g, state, who); err != nil {
			t.Fatal(err)
		}
	}
	mine := 0
	for _, l := range countLines(t, g.Path+".1", g.Path) {
		if who.owns(l) {
			mine++
		}
	}
	if mine != 1 {
		t.Errorf("a count written %d times past one rotation, want once: its line is in the log the next turn reads", mine)
	}
}
