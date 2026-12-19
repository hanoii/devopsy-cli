package activity

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// Review round 1 (Mythos) of the door's lines: what a hostile project user, and the deploy
// user's flush after it, must not be able to do to the log. A test that fails names its bug.

// review1Mark leaves the mark of a wait for a project's turn that ran out in dir, as
// doorLines.take does.
func review1Mark(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, DoorGaveUp), nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

// The deploy user's flush writes a project's mark as the one lock-gave-up it stands for, as a
// door's next turn does, and removes the mark.
//
// BUG (review 1): FlushDoorTurns runs its turn with DoorCaps{}, no caps at all, so Fate finds
// the mark's lock-gave-up over its cap key's cap of 0: the flush writes a not-written line
// ("lines past their cap not written: lock-gave-up") where no cap was reached, and never the
// lock-gave-up internals/activity.md and docs/activity.md promise of it; a second mark flushed
// in the hour is only counted under that not-written line.
func TestReview1FlushWritesTheMarksLockGaveUp(t *testing.T) {
	t.Parallel()
	g, _ := doorTestLog(t)
	root := filepath.Join(filepath.Dir(g.Path), "turns")
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	dir := filepath.Join(root, who.Project)
	up := Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "up", As: who.As, Project: who.Project}
	doorTurns(t, g, filepath.Join(dir, "state"), who, DoorCapsOf(0), up)
	review1Mark(t, dir)
	g.FlushDoorTurns(root, func(string) bool { return true }, "", time.Time{})
	var kinds []string
	for _, l := range logLinesAt(t, g.Path)[1:] {
		kinds = append(kinds, l.Kind)
		if l.As != who.As || l.Project != who.Project {
			t.Errorf("the flush's line is not the project's: %+v", l)
		}
	}
	if strings.Join(kinds, " ") != KindLockGaveUp {
		t.Errorf("the flush wrote %q for the mark, want one %s", kinds, KindLockGaveUp)
	}
	if hasMark(dir) {
		t.Error("the mark stays after the flush's write went through")
	}
}

// A mark in a directory with no state (a project's first turn held past the wait of another,
// its door ended before it wrote the state) is still the project's: the flush writes nothing
// that reads as the deploy user's own, and counts none of the deploy user's lines as the
// project's.
//
// BUG (review 1): the flush knows whose a directory is only by its state's Who
// (ReadDoorState(file).Who), the zero DoorWho where there is none, and the zero DoorWho owns
// every line with no as and no project, the deploy user's own. Its turn then (1) writes the
// mark's line with no as and no project, which reads as a line of the deploy user's, and (2)
// counts the deploy user's lines of the hour into the project's state, so the project's next
// facts find its total spent by lines it never wrote and go not-written.
func TestReview1FlushOfAMarkWithNoState(t *testing.T) {
	t.Parallel()
	g, _ := doorTestLog(t)
	root := filepath.Join(filepath.Dir(g.Path), "turns")
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	dir := filepath.Join(root, who.Project)
	// The deploy user's own lines of this hour, none of them the project's.
	const own = 5
	for i := 0; i < own; i++ {
		if !g.Append(Line{Kind: KindCompose, Phase: PhaseExec, Env: "blog/prod", Verb: "up", User: "deploy"}) {
			t.Fatal("the deploy user's line")
		}
	}
	review1Mark(t, dir)
	g.FlushDoorTurns(root, func(string) bool { return true }, "", time.Time{})
	for _, l := range logLinesAt(t, g.Path)[own:] {
		if l.As != who.As || l.Project != who.Project {
			t.Errorf("the flush wrote a line that is not the project's, for the project's mark: %+v", l)
		}
	}
	// The project's first fact after it: written, the deploy user's lines having spent none of
	// its places.
	caps := DoorCaps{Total: own, Cap: own, Keys: 1}
	up := Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "up", As: who.As, Project: who.Project}
	if f := doorTurns(t, g, filepath.Join(dir, "state"), who, caps, up); f[0] != FateWritten {
		t.Errorf("the project's first fact of the hour: %v, want written: the deploy user's %d lines spent its total of %d", fateNames(f), own, caps.Total)
	}
}

// A turn that writes its project's mark decides its own line over the state the mark's line
// left: the two never pass a total together.
//
// BUG (review 1): DoorTurn's place decides each line over the state as the log's read left it,
// and a line it decides to write is in no state until a later turn reads it back, so the
// mark's lock-gave-up and the turn's own line are both decided as the same place's: a sort at
// its total minus one takes both, one line past its total.
func TestReview1AMarksTurnKeepsTheTotal(t *testing.T) {
	t.Parallel()
	g, state := doorTestLog(t)
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	caps := DoorCaps{Total: 2, Cap: 2, Keys: 1}
	fact := func(env string) Line {
		return Line{Kind: KindCompose, Phase: PhaseExec, Env: env, Verb: "up", As: who.As, Project: who.Project}
	}
	doorTurns(t, g, state, who, caps, fact("shop/prod"))
	review1Mark(t, filepath.Dir(state))
	doorTurns(t, g, state, who, caps, fact("shop/dev"))
	written := 0
	for _, l := range logLinesAt(t, g.Path) {
		if l.Kind != KindNotWritten {
			written++
		}
	}
	if written > caps.Total {
		t.Errorf("%d lines written in the hour, past the total of %d", written, caps.Total)
	}
}

// A turn whose line is only counted and whose state cannot be written fails, and so refuses
// its request with W0016 for the admin: the line is counted unwritten, the sign the admin
// reads (--server-info).
//
// BUG (review 1): DoorTurn counts len(write) lines unwritten when its state's write fails,
// the lines it had for the log, none for a line whose fate was to be counted: the count is
// lost, the request refused and its user told to report W0016, with nothing counted in
// Unwritten for the admin to see.
func TestReview1ACountedLinesStateFailureIsCounted(t *testing.T) {
	t.Parallel()
	if os.Getuid() == 0 {
		t.Skip("root writes into any directory")
	}
	g, state := doorTestLog(t)
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	exec := Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "exec", Service: "web", As: who.As, Project: who.Project}
	doorTurns(t, g, state, who, DoorCapsOf(0), exec)
	// The project's directory takes no file: its state cannot be replaced.
	dir := filepath.Dir(state)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	fate, err := g.DoorTurn(state, who, DoorCapsOf(0), &exec, DoorGaveUpLine(who), DoorFlushMax, func() {})
	if err == nil {
		t.Fatalf("a turn whose state cannot be written went through: fate %v", fateNames([]Fate{fate}))
	}
	if n := UnwrittenCount(g.Unwritten); n == 0 {
		t.Errorf("a counted line lost with its state's write (%v) is counted unwritten %d times, want 1", err, n)
	}
}

// While a project's state cannot be written, its starts are refused with W0016: the sign of
// it stays for the admin whatever other lines the log takes meanwhile.
//
// BUG (review 1), the gap the builder named: the door's failures share the deploy user's
// Unwritten count, which any line that goes through removes (Append, another project's turn),
// so --server-info shows no W0016 while one project's directory still takes no state and its
// requests are still refused with it.
func TestReview1TheDoorsUnwrittenSignOutlivesOthersLines(t *testing.T) {
	t.Parallel()
	if os.Getuid() == 0 {
		t.Skip("root writes into any directory")
	}
	g, state := doorTestLog(t)
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	up := Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "up", As: who.As, Project: who.Project}
	dir := filepath.Dir(state)
	if err := os.MkdirAll(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if _, err := g.DoorTurn(state, who, DoorCapsOf(0), &up, DoorGaveUpLine(who), DoorFlushMax, func() {}); err == nil {
		t.Fatal("a turn whose state cannot be written went through")
	}
	if UnwrittenCount(g.Unwritten) == 0 {
		t.Fatal("a line the turn did not write is not counted unwritten")
	}
	// The deploy user's own line, which the log takes.
	if !g.Append(Line{Kind: KindCompose, Phase: PhaseExec, Env: "blog/prod", Verb: "up", User: "deploy"}) {
		t.Fatal("the deploy user's line")
	}
	if UnwrittenCount(g.Unwritten) == 0 {
		t.Error("no sign of W0016 once another line went through, while the project's directory still takes no state and its starts are still refused with W0016")
	}
}

// A count's line of the door's reads back under the name its state owes it under, whatever
// the lengths its project chose (a service's name, an environment's, a release's): a count
// whose line lost a key field to Encode's cut would never be paid, and be appended again by
// every turn. It holds only because a count's line leaves off what the door fills its first
// line with (op, user, pid, boot) and so is the shorter of the two; this keeps it true when a
// field is added to either.
func TestReview1ACountsLineReadsBackAsOwed(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 19, 10, 30, 0, 0, time.UTC)
	hour, last := now.Format(HourFormat), Time(now)
	const boot = "0f0e0d0c-0b0a-0908-0706-050403020100"
	for _, user := range []string{"d", "devopsy"} {
		for _, pid := range []int{7, 4194304} {
			for _, env := range []int{9, MaxDoorEnv} {
				for _, rel := range []int{0, 255} {
					for svc := 0; svc <= 900; svc++ {
						for _, count := range []int{1, 1000000} {
							l := Line{Kind: KindCompose, Phase: PhaseExec, Env: strings.Repeat("e", env-5) + "/prod", Verb: "exec",
								Service: strings.Repeat("s", svc), Release: strings.Repeat("r", rel), TTY: true,
								As: "devopsy-shop", Project: "00000000000000aa", Op: "1764597611.3fa2c1", User: user, Pid: pid, Boot: boot}
							b, err := Encode(l, now, MaxDoorLine)
							if err != nil {
								t.Fatal(err)
							}
							var cut Line
							if err := json.Unmarshal(b, &cut); err != nil {
								t.Fatal(err)
							}
							key, _ := countedKey(cut)
							e := &countEntry{Line: key, Hour: hour, Count: count, Last: last}
							cb, err := Encode(e.countLine(), now, MaxDoorLine)
							if err != nil {
								t.Fatal(err)
							}
							var back Line
							if err := json.Unmarshal(cb, &back); err != nil {
								t.Fatal(err)
							}
							if owedName(back) != countKey(key)+" "+hour || back.Count != count || back.Last != last {
								t.Fatalf("user %q, pid %d, env %d, release %d, service %d, count %d: the count's line reads back as another's:\n%s", user, pid, env, rel, svc, count, cb)
							}
						}
					}
				}
			}
		}
	}
}

// A turn leaves in its project's directory only its lock, its state and a mark: what a door
// ended inside its state's write left there (the temporary file its rename never took) goes
// with the next turn, which holds the lock and so knows no other writer has one.
//
// BUG (review 1): DoorState.write makes a temporary file of a random name beside the state
// and renames it, and nothing ever removes one a door ended between the two left (a kill, an
// out of memory in its caller's control group, both a project user's to bring about): each is
// a copy of the state, a few hundred KiB at the worst, beside the deploy user's server.yaml,
// with no bound on how many, where the plan holds that nothing a caller does adds a byte
// beyond the state and the mark.
func TestReview1ATurnSweepsAnEndedTurnsTemporaryState(t *testing.T) {
	t.Parallel()
	g, state := doorTestLog(t)
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	up := Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "up", As: who.As, Project: who.Project}
	doorTurns(t, g, state, who, DoorCapsOf(0), up)
	// A door ended between its state's temporary file and its rename, as write makes it.
	left, err := os.CreateTemp(filepath.Dir(state), "."+filepath.Base(state)+".*")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := left.WriteString(`{"hour":"2000-01-01T00:00:00Z"}`); err != nil {
		t.Fatal(err)
	}
	left.Close()
	doorTurns(t, g, state, who, DoorCapsOf(0), up)
	g.FlushDoorTurns(filepath.Dir(filepath.Dir(state)), func(string) bool { return true }, "", time.Time{})
	des, err := os.ReadDir(filepath.Dir(state))
	if err != nil {
		t.Fatal(err)
	}
	for _, de := range des {
		if n := de.Name(); n != "lock" && n != "state" && n != DoorGaveUp {
			t.Errorf("left in the project's directory after a turn and a flush: %s", n)
		}
	}
}

// A lock the flush lets go is free at once: a turn right after a flush never finds its
// project's lock held, whatever the deploy user's devopsy starts beside its flush.
//
// BUG (review 1): FlushDoorTurns lets each lock go by closing its file alone, where every flock
// devopsy takes in Go goes by pathlock.Release, its unlock and then the close
// (internals/uids.md): a fork in flight anywhere in the process holds a copy of every
// descriptor until its exec, and the lock stays held while a copy is open. The sweep's flush
// runs in the deploy user's devopsy as an operation starts its commands: a project's turn
// then waits, and says so, on a lock nobody holds, and the server's own line from a door,
// whose turn is tried once, is left out.
func TestReview1TheFlushLetsItsLocksGo(t *testing.T) {
	t.Parallel()
	g, state := doorTestLog(t)
	dir := filepath.Dir(state)
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	doorTurns(t, g, state, who, DoorCapsOf(0), Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "up", As: who.As, Project: who.Project})
	// What the deploy user's devopsy does beside a sweep: it starts commands.
	stop := make(chan struct{})
	var forks sync.WaitGroup
	for range 8 {
		forks.Add(1)
		go func() {
			defer forks.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_ = exec.Command("true").Run()
				}
			}
		}()
	}
	defer func() {
		close(stop)
		forks.Wait()
	}()
	const flushes = 200
	held := 0
	for range flushes {
		// A mark, so that the flush takes the directory's lock.
		review1Mark(t, dir)
		g.FlushDoorTurns(filepath.Dir(dir), func(string) bool { return true }, "", time.Time{})
		f, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		ok, err := tryLock(f)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			held++
		}
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}
	if held > 0 {
		t.Errorf("the lock was still held right after %d of %d flushes", held, flushes)
	}
}
