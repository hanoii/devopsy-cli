package activity

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Review round 2 (Mythos): the owed counts' marks, the flush and the projects' signs.

// owedCount leaves who's state under root owing one count of a past hour (two execs past the
// first), as its next turn finds it, and gives the state's file.
func owedCount(t *testing.T, g Log, root string, who DoorWho) string {
	t.Helper()
	state := filepath.Join(root, who.Project, "state")
	exec := Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "exec", As: who.As, Project: who.Project}
	doorTurns(t, g, state, who, DoorCapsOf(0), exec, exec, exec)
	st := ReadDoorState(state)
	st.Hour = "2000-01-01T00:00:00Z"
	for _, e := range st.Counts {
		e.Hour = st.Hour
	}
	if err := st.write(state); err != nil {
		t.Fatal(err)
	}
	return state
}

// countLines are the counts' lines among the logs at paths, as the reader reads them.
func countLines(t *testing.T, paths ...string) []Line {
	t.Helper()
	var counts []Line
	for _, p := range paths {
		for _, l := range logLinesAt(t, p) {
			if l.Count > 0 {
				counts = append(counts, l)
			}
		}
	}
	return counts
}

// markedOwed are the counts the state in file owes and holds as written to a file of the log's
// (countEntry.Ino).
func markedOwed(file string) int {
	n := 0
	for _, e := range ReadDoorState(file).Owed {
		if e != nil && e.Ino != 0 {
			n++
		}
	}
	return n
}

// A turn ended inside its write (a door killed between two pages of it) leaves the count it owed
// marked as written in its state and that count's line cut short at the log's end: the next turn
// owes it again and writes it, so an hour's count is never lost to a kill.
//
// BUG (review 2, Mythos): it fails. The next turn's read stops before the cut piece, which has no
// newline, so short of the file's size: readLog takes the file for one it did not follow to its
// end, and settle counts the marked count as paid. Its line is in the log nowhere and the state
// owes nothing: the hour's count is lost, with no rotation at all.
func TestOwedCountOfATurnCutInItsWriteIsOwedAgain(t *testing.T) {
	t.Parallel()
	g, _ := doorTestLog(t)
	root := filepath.Join(filepath.Dir(g.Path), "turns")
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	state := owedCount(t, g, root, who)
	// The turn that writes the count, a flush's, killed inside its write: half its bytes.
	cut := g
	cut.test = &turnHooks{endAt: func(step string) bool { return step == "cut" }, noSync: true}
	if _, err := cut.DoorTurn(state, who, DoorCapsOf(0), nil, DoorGaveUpLine(who), 0, func() {}); err != nil {
		t.Fatal(err)
	}
	if n := len(countLines(t, g.Path)); n != 0 || markedOwed(state) != 1 {
		t.Fatalf("the cut turn left %d count lines whole and %d counts marked, want none and one", n, markedOwed(state))
	}
	// The project's next request, then a flush.
	up := Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "up", As: who.As, Project: who.Project}
	doorTurns(t, g, state, who, DoorCapsOf(0), up)
	g.FlushDoorTurns(root, liveOwners(who), stampTest, "", time.Time{})
	counts := countLines(t, g.Path)
	if len(counts) != 1 || counts[0].Count != 2 {
		t.Errorf("the count of a turn cut inside its write: %d count lines in the log, want the one of 2 written again; the state owes %d", len(counts), len(ReadDoorState(state).Owed))
	}
}

// A count its turn marked as written and never wrote (a door or a flush ended between its state
// and its write) is still the project's debt, whoever comes next: the deploy user's flush writes
// it, or keeps it in sight, for a user who does not ask again, and never removes a gone user's
// directory with it.
//
// BUG (review 2, Mythos): it fails for both. The flush reads a state by what it has due, and a
// marked count is not due: the state is quiet, so the flush takes no turn that would find the
// count's line missing. A live user's count stays unwritten until that user asks again, and
// --activity's pending rows leave it out as written; a gone user's directory is removed with it
// (Empty), and the count is lost.
func TestFlushKeepsACountMarkedWrittenAndNeverWritten(t *testing.T) {
	t.Parallel()
	for _, live := range []bool{true, false} {
		g, _ := doorTestLog(t)
		root := filepath.Join(filepath.Dir(g.Path), "turns")
		who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
		state := owedCount(t, g, root, who)
		// The turn that writes the count ended between its state and its write.
		ended := g
		ended.test = &turnHooks{endAt: func(step string) bool { return step == "state" }}
		if _, err := ended.DoorTurn(state, who, DoorCapsOf(0), nil, DoorGaveUpLine(who), 0, func() {}); err != nil {
			t.Fatal(err)
		}
		if n := len(countLines(t, g.Path)); n != 0 || markedOwed(state) != 1 {
			t.Fatalf("live %v: the ended turn left %d count lines and %d counts marked, want none and one", live, n, markedOwed(state))
		}
		owners := liveOwners()
		if live {
			owners = liveOwners(who)
		}
		// Two flushes: one that finds the line missing, one for what that one left.
		g.FlushDoorTurns(root, owners, stampTest, "", time.Time{})
		g.FlushDoorTurns(root, owners, stampTest, "", time.Time{})
		written := len(countLines(t, g.Path))
		pending := len(DoorPendingLines(root))
		_, err := os.Stat(filepath.Dir(state))
		if written != 1 && pending != 1 {
			t.Errorf("live %v: a count marked written and never written: %d count lines in the log and %d pending after the flush, its directory there: %v; want it written, or kept and shown as due",
				live, written, pending, err == nil)
		}
	}
}

// reusedInode makes the log at path anew as a file that has the inode number ino, as a log's
// rotation makes it on a filesystem that gives a removed file's number to the next one made
// (ext4, XFS): false where this one gives it to none of the files tried.
func reusedInode(t *testing.T, path string, ino uint64) bool {
	t.Helper()
	dir := filepath.Dir(path)
	var spare []string
	defer func() {
		for _, s := range spare {
			_ = os.Remove(s)
		}
	}()
	for i := range 512 {
		name := filepath.Join(dir, "new."+string(rune('a'+i%26))+string(rune('a'+i/26)))
		f, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		fi, err := f.Stat()
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
		if fi.Sys().(*syscall.Stat_t).Ino == ino {
			if err := os.Rename(name, path); err != nil {
				t.Fatal(err)
			}
			return true
		}
		spare = append(spare, name)
	}
	return false
}

// An owed count is written once, whatever the log's files become: where the file it was written
// to is removed after its rotations and its inode's number given to a later log (ext4 and XFS
// give a removed file's number to the next file made), the project's next turn still takes the
// count for written.
//
// BUG (review 2, Mythos): it fails where the filesystem gives the number again (skipped where it
// does not, btrfs and tmpfs). A project's state names the log's file by its inode's number alone
// (Position.Ino, countEntry.Ino), which a project quiet across three rotations finds on another
// file: the turn reads on from its old offset in the new log, takes the file the count went to
// for followed to its end with no line of the count's, and writes the count a second time.
func TestOwedCountWrittenOnceWhenTheLogsInodeIsGivenAgain(t *testing.T) {
	t.Parallel()
	g, _ := doorTestLog(t)
	root := filepath.Join(filepath.Dir(g.Path), "turns")
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	state := owedCount(t, g, root, who)
	if _, err := g.DoorTurn(state, who, DoorCapsOf(0), nil, DoorGaveUpLine(who), 0, func() {}); err != nil {
		t.Fatal(err)
	}
	if n := len(countLines(t, g.Path)); n != 1 || markedOwed(state) != 1 {
		t.Fatalf("the count's turn left %d count lines and %d counts marked, want one and one", n, markedOwed(state))
	}
	fi, err := os.Stat(g.Path)
	if err != nil {
		t.Fatal(err)
	}
	ino := fi.Sys().(*syscall.Stat_t).Ino
	// Rotated out and compressed: its lines kept in another file, its own removed.
	old, err := os.ReadFile(g.Path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(g.Path+".3", old, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(g.Path); err != nil {
		t.Fatal(err)
	}
	if !reusedInode(t, g.Path, ino) {
		t.Skip("this filesystem gives a removed file's inode number to no file made after it")
	}
	if err := os.WriteFile(g.Path+".1", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// The new log grown past where the project's read of the old one ended, by another's lines.
	other := DoorWho{As: "devopsy-blog", Project: "00000000000000bb"}
	for _, env := range []string{"blog/prod", "blog/dev", "blog/qa", "blog/test"} {
		doorTurns(t, g, filepath.Join(root, other.Project, "state"), other, DoorCapsOf(0), Line{Kind: KindCompose, Phase: PhaseExec, Env: env, Verb: "up", As: other.As, Project: other.Project})
	}
	up := Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "up", As: who.As, Project: who.Project}
	doorTurns(t, g, state, who, DoorCapsOf(0), up)
	if n := len(countLines(t, g.Path+".3", g.Path+".1", g.Path)); n != 1 {
		t.Errorf("the hour's count written %d times once the log's inode number was given again, want once", n)
	}
}

// A project's sign says W0016 in --server-info (DoorSigns) only while something keeps its lines
// from the log: once the log and the project's state take writes again, what the deploy user
// runs (its flush, in every sweep and --gc) ends the sign, a user's who does not ask again and
// a user's since gone, whose directory was never made (a disk with no block for it, and room
// for the sign's empty file).
//
// BUG (review 2, Mythos): it fails for both. Only a line of the project user's own ends its sign
// (DoorTurn), and the flush walks directories alone: a user who does not ask again is warned of
// for as long, with a fix (free the disks) that ends nothing, and a sign with no directory, its
// user gone, is warned of for good, by its id.
func TestFlushEndsASignOnceItsCauseIsGone(t *testing.T) {
	t.Parallel()
	g, _ := doorTestLog(t)
	root := filepath.Join(filepath.Dir(g.Path), "turns")
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	state := filepath.Join(root, who.Project, "state")
	up := Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "up", As: who.As, Project: who.Project}
	// A line the log does not take, then the log taking lines again.
	if err := os.Chmod(g.Path, 0o400); err != nil {
		t.Fatal(err)
	}
	if _, err := g.DoorTurn(state, who, DoorCapsOf(0), &up, DoorGaveUpLine(who), DoorFlushMax, func() {}); err == nil {
		t.Skip("the log takes a line whatever its mode (root)")
	}
	if err := os.Chmod(g.Path, 0o600); err != nil {
		t.Fatal(err)
	}
	// A user gone, its sign with no directory.
	gone := filepath.Join(root, "00000000000000cc"+DoorSignSuffix)
	if err := os.WriteFile(gone, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if signs := DoorSigns(root); len(signs) != 2 {
		t.Fatalf("the signs before the flush: %q, want the two", signs)
	}
	g.FlushDoorTurns(root, liveOwners(who), stampTest, "", time.Time{})
	if err := DoorTakesFiles(root); err != nil {
		t.Fatal(err)
	}
	for _, name := range DoorSigns(root) {
		switch name {
		case who.Project:
			t.Errorf("the sign of a live user who does not ask again outlives its cause and the deploy user's flush: %s", name)
		default:
			t.Errorf("the sign of a user gone, with no directory, outlives the flush: %s", name)
		}
	}
}

// A line the door writes for what it is about to let through is in a file of the log's once its
// turn says it is written. The turn opens the log before it writes its state, and the log's
// rotation keeps the file a writer had open readable for one rotation (delaycompress): a door
// stopped between that open and its write (frozen or starved by its caller) for two rotations
// writes into a file compressed and removed since, and its turn must not take that for a line
// written.
//
// BUG (review 2, Mythos): it fails. The turn writes through the descriptor it opened whatever
// became of its file: the write into a file with no name left succeeds, the turn answers
// written, and the request goes on, a start among them, with its line in no file of the log's,
// and nothing counted unwritten.
func TestDoorTurnsLineLandsInAFileOfTheLogs(t *testing.T) {
	t.Parallel()
	g, _ := doorTestLog(t)
	root := filepath.Join(filepath.Dir(g.Path), "turns")
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	state := filepath.Join(root, who.Project, "state")
	// A rotation as logrotate's, with compress and delaycompress: the file rotated before the
	// last is compressed and removed (here its lines kept under another name), the log becomes
	// its .1, and a new log is made.
	rotate := func() {
		if old, err := os.ReadFile(g.Path + ".1"); err == nil {
			if err := os.WriteFile(g.Path+".2", old, 0o600); err != nil {
				t.Error(err)
			}
			if err := os.Remove(g.Path + ".1"); err != nil {
				t.Error(err)
			}
		}
		if err := os.Rename(g.Path, g.Path+".1"); err != nil {
			t.Error(err)
		}
		if err := os.WriteFile(g.Path, nil, 0o600); err != nil {
			t.Error(err)
		}
	}
	// The door stopped between its state and its write, the log rotated twice meanwhile.
	stopped := g
	stopped.test = &turnHooks{noSync: true, endAt: func(step string) bool {
		if step == "state" {
			rotate()
			rotate()
		}
		return false
	}}
	up := Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "up", As: who.As, Project: who.Project}
	fate, err := stopped.DoorTurn(state, who, DoorCapsOf(0), &up, DoorGaveUpLine(who), DoorFlushMax, func() {})
	found := 0
	for _, p := range []string{g.Path, g.Path + ".1", g.Path + ".2"} {
		for _, l := range logLinesAt(t, p) {
			if l.Verb == "up" {
				found++
			}
		}
	}
	if err == nil && fate == FateWritten && found == 0 {
		t.Errorf("a turn stopped before its write for two rotations says its line is written, and no file of the log's holds it (%d counted unwritten)", UnwrittenCount(g.Unwritten))
	}
}

// An hour's count is written once, whatever its key holds, and a project's turns write nothing
// past its caps. A count's line carries its key's fields with its count, hour and last, which
// the first line of its key did not carry, in place of that line's user, pid and boot: at the
// door's cap it can be the longer of the two by a few bytes. Its key must then still be read
// from it as written, or the count is taken for never written and written again.
//
// BUG (review 2, Mythos): it fails. A key is read from its first line as cut to the door's cap
// (encoded), and its count's line is cut on its own when it is written (Encode in writeOnly):
// with a service's name of the length that just fits the first line (the door takes a name of
// any length from the project user's file), the count's line is over the cap, so Encode drops
// its service. The next turn reads a count's line of another key, pays nothing, finds the file
// followed to its end with no line of the count's (settle) and owes it again: every turn of
// the project's appends the count's line once more, for good, outside every cap, since an owed
// count spends none. With many such keys a project user grows the log by fifty lines a
// request, until the disk is full and the door refuses every tenant's starts.
func TestOwedCountOfAKeyAtTheDoorsCapIsWrittenOnce(t *testing.T) {
	t.Parallel()
	g, _ := doorTestLog(t)
	root := filepath.Join(filepath.Dir(g.Path), "turns")
	who := DoorWho{As: "devopsy-shop", Project: "00000000000000aa"}
	state := filepath.Join(root, who.Project, "state")
	// An exec's line as the door fills it for a caller that hands it no op, on a service named
	// by n bytes.
	exec := func(n int) Line {
		return Line{Kind: KindCompose, Phase: PhaseExec, Env: "shop/prod", Verb: "exec", Service: strings.Repeat("a", n), As: who.As, Project: who.Project,
			User: "devopsy", Pid: 123456, Boot: "0f0e0d0c-0b0a-4908-8706-050403020100"}
	}
	// The longest name the door's cap keeps in the line.
	n := MaxDoorLine
	for ; n > 0; n-- {
		cut, err := g.encoded(exec(n), time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if cut.Service != "" {
			break
		}
	}
	l := exec(n)
	// Its first line of the hour, written with the name whole, then more of its key, counted.
	if fates := strings.Join(fateNames(doorTurns(t, g, state, who, DoorCapsOf(0), l, l, l)), " "); fates != "written counted counted" {
		t.Fatalf("the execs' fates: %s", fates)
	}
	if ls := logLinesAt(t, g.Path); len(ls) != 1 || ls[0].Service != l.Service {
		t.Fatalf("the first line of the key: %d lines, its service's name %d bytes of %d", len(ls), len(ls[0].Service), n)
	}
	// The hour over, as after a thousand more of them: one request every few seconds.
	st := ReadDoorState(state)
	st.Hour = "2000-01-01T00:00:00Z"
	for _, e := range st.Counts {
		e.Hour, e.Count = st.Hour, 1000
	}
	if err := st.write(state); err != nil {
		t.Fatal(err)
	}
	// The project's next requests, each a turn: the same exec, written once and then counted.
	const turns = 6
	for range turns {
		doorTurns(t, g, state, who, DoorCapsOf(0), l)
	}
	counts := countLines(t, g.Path)
	if len(counts) != 1 {
		kept := 0
		for _, c := range counts {
			if c.Service == l.Service {
				kept++
			}
		}
		t.Errorf("the hour's count written %d times in %d turns, want once; %d of its lines name its service, and the state still owes %d",
			len(counts), turns, kept, len(ReadDoorState(state).Owed))
	}
}
