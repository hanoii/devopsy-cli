package activity

import (
	"bytes"
	"encoding/json"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Review 3 (Opus): a project's sign and the server's count of lines not taken are removed after
// the turn lets its lock go (DoorTurn: letGo, then logTakes or the sync, then the removals). A
// turn of the same project that runs in that moment and fails (its state, or the log, takes no
// write) leaves its sign and counts its line, which the first turn's late removal then takes
// away: W0016 then names no one while the project's last line was not taken, and the project's
// stop that went through unwritten (104) leaves no trace. A caller stops its first door right
// after the lock is let go (inside its fsync) to bring it about. Fails while the bug stands.
func TestReview3OpusSignOutlivesATurnThatLetItsLockGo(t *testing.T) {
	t.Parallel()
	if os.Getuid() == 0 {
		t.Skip("root writes into any directory")
	}
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	for _, counted := range []bool{false, true} {
		g, state := doorTestLog(t)
		dir := filepath.Dir(state)
		// A key whose first line is in the log already, so the counted turn has nothing for the
		// log and ends the sign by its probe (logTakes); the other writes a line and syncs.
		exec := Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "exec", As: who.As, Project: who.Project}
		up := Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "up", As: who.As, Project: who.Project}
		doorTurns(t, g, state, who, DoorCapsOf(0), exec)
		first := up
		if counted {
			first = exec
		}
		stop := Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "stop", As: who.As, Project: who.Project}
		unlock := func() {
			// The project's next door, its turn right as the lock was let go: its state takes no
			// write (a disk that filled meanwhile).
			if err := os.Chmod(dir, 0o500); err != nil {
				t.Error(err)
			}
			_, err := g.DoorTurn(state, who, DoorCapsOf(0), &stop, DoorGaveUpLine(who), DoorFlushMax, func() {})
			if err := os.Chmod(dir, 0o700); err != nil {
				t.Error(err)
			}
			if err == nil {
				t.Error("the second turn's state took its write")
			}
		}
		fate, err := g.DoorTurn(state, who, DoorCapsOf(0), &first, DoorGaveUpLine(who), DoorFlushMax, unlock)
		if err != nil {
			t.Fatal(err)
		}
		if counted != (fate == FateCounted) {
			t.Fatalf("counted %v: the first turn's fate %v", counted, fateNames([]Fate{fate}))
		}
		if !slices.Contains(DoorSigns(filepath.Dir(dir)), filepath.Base(dir)) {
			t.Errorf("counted %v: the sign of a turn that failed after the last one let its lock go is gone", counted)
		}
		if n := UnwrittenCount(g.Unwritten); n != 1 {
			t.Errorf("counted %v: %d lines counted not taken, want the failed turn's one", counted, n)
		}
	}
}

// Review 3 (Opus): a turn after a rotation reads the new log 4 MiB at most from its start and
// leaves its next read there, mid-file, where the same inode's read would have gone on from the
// log's end as it found it (readLog's skip holds only while the inode is the same). The
// project's line that turn appends lands at the log's end, past where the next read stops
// before it skips: it is never read, its place never spent, and a cap key holds one line more
// than its cap in the hour. It takes more than 8 MiB of others' lines in the new log before the
// project's first turn after a rotation (a busy server and a project quiet since the last one).
// Fails while the bug stands.
func TestReview3OpusAReadAfterARotationSpendsTheProjectsLine(t *testing.T) {
	t.Parallel()
	g, state := doorTestLog(t)
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	caps := DoorCaps{Total: 100, Cap: 2, Keys: 10}
	up := Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "up", As: who.As, Project: who.Project}
	doorTurns(t, g, state, who, caps, up)
	rotateLog(t, g.Path)
	// Others' lines in the new log, past twice the read's 4 MiB.
	other := Line{T: Time(time.Now()), Kind: KindCompose, Phase: PhaseExec, Env: "blog/prod", Verb: "up", As: "devopsy-blog", Project: "00000000000000bb", Msg: strings.Repeat("x", 900)}
	b, err := json.Marshal(other)
	if err != nil {
		t.Fatal(err)
	}
	b = append(b, '\n')
	if err := os.WriteFile(g.Path, bytes.Repeat(b, 2*doorReadMax/len(b)+2), 0o600); err != nil {
		t.Fatal(err)
	}
	fates := doorTurns(t, g, state, who, caps, up, up, up)
	n := 0
	for _, l := range append(logLinesAt(t, g.Path+".1"), logLinesAt(t, g.Path)...) {
		if l.Project == who.Project && l.Kind == KindCompose && l.Count == 0 {
			n++
		}
	}
	if n > caps.Cap {
		t.Errorf("%d up lines of one cap key in the hour, past its cap of %d (fates %v)", n, caps.Cap, fateNames(fates))
	}
}

// Review 3 (Opus): a turn removes the project's mark after its write (DoorTurn), whatever
// happened to the mark meanwhile. A wait that ran out while that turn held the lock after its
// mark's line was written (its door stopped between the write and the removal, the lock held)
// finds the mark there and leaves it as it is, and the turn then removes it: the hold that made
// that wait give up, which came after the line, is in no line and in no mark, where Decided 101
// has every hold in the log once the lock is free. Fails while the bug stands.
func TestReview3OpusAGiveUpAfterTheMarksLineKeepsItsMark(t *testing.T) {
	t.Parallel()
	g, state := doorTestLog(t)
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	dir := filepath.Dir(state)
	markIn(t, dir)
	up := Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "up", As: who.As, Project: who.Project}
	g.test = &turnHooks{noSync: true, endAt: func(step string) bool {
		if step == "written" {
			// Another door's wait for the lock, held by this turn past its write, runs out: it
			// leaves the mark as doorLines.take does.
			f, err := os.OpenFile(filepath.Join(dir, DoorGaveUp), os.O_CREATE|os.O_WRONLY, 0o600)
			if err != nil {
				t.Error(err)
			} else {
				f.Close()
			}
		}
		return false
	}}
	if _, err := g.DoorTurn(state, who, DoorCapsOf(0), &up, DoorGaveUpLine(who), DoorFlushMax, func() {}); err != nil {
		t.Fatal(err)
	}
	gaveUp := 0
	for _, l := range logLinesAt(t, g.Path) {
		if l.Kind == KindLockGaveUp {
			gaveUp++
		}
	}
	if gaveUp != 1 {
		t.Fatalf("%d lock-gave-up lines, want the first mark's", gaveUp)
	}
	if !hasMark(dir) {
		t.Error("a wait that ran out after the mark's line was written left no mark")
	}
}

// Review 3 (Opus), a property: turns of two projects in any order across hours, each ended
// after any step as a kill ends it, with the log rotated between turns or inside one (after
// its state's write, after its open) but never twice between two turns of one project, which
// The caps accept as a turn's lines unread. No cap key and no total holds more lines in an hour,
// across the log's files, than its cap; once two flushes went, every count a turn made is in
// a count's line, each once.
func TestReview3OpusTurnsHoldAcrossRotations(t *testing.T) {
	t.Parallel()
	caps := DoorCaps{Total: 12, Cap: 4, Keys: 3}
	hour := time.Now().UTC().Truncate(time.Hour).Add(-time.Hour)
	for seed := range int64(60) {
		r := rand.New(rand.NewPCG(uint64(seed), 3))
		g, _ := doorTestLog(t)
		root := filepath.Join(filepath.Dir(g.Path), "turns")
		clock := hour
		end, inside := "", ""
		kept := 0
		var files []string
		rotate := func() {
			kept++
			old := g.Path + ".old" + strconv.Itoa(kept)
			if _, err := os.Stat(g.Path + ".1"); err == nil {
				if err := os.Rename(g.Path+".1", old); err != nil {
					t.Fatal(err)
				}
				files = append(files, old)
			}
			if err := os.Rename(g.Path, g.Path+".1"); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(g.Path, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		// since is the rotations since each project's last turn.
		since := map[string]int{"aa": 0, "bb": 0}
		g.test = &turnHooks{clock: func() time.Time { return clock }, endAt: func(step string) bool {
			if step == inside {
				rotate()
				for k := range since {
					since[k]++
				}
			}
			return step == end
		}, noSync: true}
		whos := []DoorWho{{As: "devopsy-shop", Project: "aa"}, {As: "devopsy-blog", Project: "bb"}}
		counted := 0
		for i := range 90 {
			clock = clock.Add(time.Duration(r.IntN(240)) * time.Second)
			who := whos[r.IntN(2)]
			// A rotation between turns, where neither project saw one since its last turn.
			if r.IntN(6) == 0 && since["aa"] == 0 && since["bb"] == 0 {
				rotate()
				since["aa"], since["bb"] = 1, 1
			}
			inside = ""
			if since[who.Project] == 0 && since[otherOf(who.Project)] == 0 && r.IntN(8) == 0 {
				inside = [...]string{"state", "open", "written"}[r.IntN(3)]
			}
			l := Line{As: who.As, Project: who.Project, Pid: i + 1, Env: who.Project + "/e" + strconv.Itoa(r.IntN(3))}
			switch r.IntN(3) {
			case 0:
				l.Kind, l.Phase, l.Verb = KindCompose, PhaseExec, "up"
			case 1:
				l.Kind, l.Phase, l.Verb = KindCompose, PhaseExec, "exec"
			default:
				l.Kind, l.Phase, l.Asked = KindDoorRefused, PhaseNote, "up"
			}
			end = [...]string{"", "", "", "", "state", "open", "cut", "written", "append"}[r.IntN(9)]
			fate, _ := g.DoorTurn(filepath.Join(root, who.Project, "state"), who, caps, &l, DoorGaveUpLine(who), DoorFlushMax, func() {})
			// A rotation inside the turn came after its read: its next read crosses it.
			since[who.Project] = 0
			if inside != "" {
				since[who.Project] = 1
			}
			if fate == FateCounted {
				counted++
			}
		}
		end, inside = "", ""
		clock = clock.Add(2 * time.Hour)
		for range 2 {
			for _, who := range whos {
				if _, err := g.DoorTurn(filepath.Join(root, who.Project, "state"), who, caps, nil, DoorGaveUpLine(who), 0, func() {}); err != nil {
					t.Fatal(err)
				}
			}
		}
		all := append(append(files, g.Path+".1"), g.Path)
		var ls []Line
		for _, f := range all {
			ls = append(ls, logLinesAt(t, f)...)
		}
		paid, names := 0, map[string]bool{}
		type hourKey struct{ project, hour, key string }
		spent, totals := map[hourKey]int{}, map[hourKey]int{}
		for _, l := range ls {
			if l.Count > 0 {
				name := l.Project + " " + owedName(l)
				if names[name] {
					t.Fatalf("seed %d: a count written twice: %s", seed, name)
				}
				names[name] = true
				paid += int(l.Count)
				continue
			}
			if l.Kind == KindNotWritten {
				continue
			}
			when, _ := l.When()
			h := when.UTC().Format(HourFormat)
			spent[hourKey{l.Project, h, capKey(l)}]++
			totals[hourKey{l.Project, h, sortOf(l)}]++
		}
		for k, n := range spent {
			if n > caps.Cap {
				t.Fatalf("seed %d: %d lines of one cap key in an hour, past %d: %+v", seed, n, caps.Cap, k)
			}
		}
		for k, n := range totals {
			if n > caps.Total {
				t.Fatalf("seed %d: %d lines of %s in an hour, past %d", seed, n, k.key, caps.Total)
			}
		}
		if paid != counted {
			t.Fatalf("seed %d: %d counted by the turns, %d in the log's counts' lines", seed, counted, paid)
		}
	}
}

func otherOf(project string) string {
	if project == "aa" {
		return "bb"
	}
	return "aa"
}

// Review 3 (Opus), a property through the turn itself: a door's line with every field of its
// key at a hostile length (a service's name of any length, a release's directory up to a name's
// 255 bytes, an environment past MaxDoorEnv as the door fills it, a login at its longest), and
// the fields the door fills beside it (op, user, pid, boot), is counted only where its count's
// line pays it: once the hour is over, each count is written once and paid, never again at a
// later turn, and what the turns counted is what the counts' lines say.
func TestReview3OpusAHostileKeyIsNeverWrittenAgain(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewPCG(7, 11))
	words := func(max int) string { return strings.Repeat("x", r.IntN(max+1)) }
	hour := time.Now().UTC().Truncate(time.Hour).Add(-2 * time.Hour)
	for i := range 150 {
		g, state := doorTestLog(t)
		clock := hour
		g.test = &turnHooks{clock: func() time.Time { return clock }, noSync: true}
		who := DoorWho{As: "devopsy-" + strings.Repeat("u", r.IntN(24)), Project: "0123456789abcdef"}
		l := Line{As: who.As, Project: who.Project, Env: DoorEnv(words(260) + "/" + words(60)), User: "devopsy", Pid: 4194304,
			Boot: "0f0e0d0c-0b0a-4908-8706-050403020100", Op: "1764597611.3fa2c1"}
		switch i % 3 {
		case 0:
			l.Kind, l.Phase, l.Verb, l.Service, l.Release, l.TTY = KindCompose, PhaseExec, "exec", words(1200), words(255), r.IntN(2) == 0
			l.Flags = []string{"-T", "-e", "-w", "-u"}
		case 1:
			l.Kind, l.Phase, l.What = KindDoorRequest, PhaseExec, DoorFormClass("snapshot tar")
		default:
			exit := 5
			l.Kind, l.Phase, l.Asked, l.Exit, l.Code, l.What = KindDoorRefused, PhaseNote, "compose", &exit, "W0013", DoorRefusedVet
		}
		counted := 0
		for range 4 {
			clock = clock.Add(time.Minute)
			if fs := doorTurns(t, g, state, who, DoorCapsOf(0), l); fs[0] == FateCounted {
				counted++
			}
		}
		clock = clock.Add(time.Hour)
		for range 3 {
			if err := flushTurn(t, g, state, who); err != nil {
				t.Fatal(err)
			}
		}
		clock = clock.Add(time.Hour)
		doorTurns(t, g, state, who, DoorCapsOf(0), l)
		paid := 0
		names := map[string]bool{}
		for _, c := range countLines(t, g.Path) {
			if names[owedName(c)] {
				t.Fatalf("case %d: a count's line written again: %s", i, owedName(c))
			}
			names[owedName(c)] = true
			paid += int(c.Count)
		}
		if paid != counted || len(ReadDoorState(state).Owed) != 0 {
			t.Fatalf("case %d: %d counted, %d in the counts' lines, %d still owed", i, counted, paid, len(ReadDoorState(state).Owed))
		}
	}
}
