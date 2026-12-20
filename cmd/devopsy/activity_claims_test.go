package main

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// A project user's read of its open operations (--door-read records) lists each record under its
// environments as the reader prints it, its state by its lock (cut where none holds it), at
// most maxUserRecords, a new one none.
func TestDoorReadListsAUsersOpenRecords(t *testing.T) {
	t.Parallel()
	tree := filepath.Join(t.TempDir(), "shop")
	base := filepath.Join(tree, "prod")
	if err := os.MkdirAll(filepath.Join(base, "releases"), 0o755); err != nil {
		t.Fatal(err)
	}
	for pid := 1000; pid < 1000+maxUserRecords+2; pid++ {
		l := activity.Line{T: activity.Time(time.Now()), Op: "1764597611.3fa2c1", Kind: activity.KindRelease, Phase: activity.PhaseStart, Env: "shop/prod", Pid: pid}
		record := filepath.Join(base, activity.RecordName(activity.KindRelease, pid))
		write(t, record, "", 0o600)
		if err := activity.WriteRecord(record, activity.RecordOf(l)); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(base, activity.RecordName(activity.KindSync, 999)+activity.NewSuffix), "", 0o600)
	out, code := runDevopsy(t, tree, nil, doorReadFlag, "records", tree)
	es := activityEntries(out)
	if code != 0 || len(es) != maxUserRecords {
		t.Fatalf("(%d) %d records, want %d:\n%s", code, len(es), maxUserRecords, out)
	}
	for _, e := range es {
		if e.Open != activity.OpenCut || e.Line.Kind != activity.KindRelease || e.Line.Env != "shop/prod" {
			t.Errorf("an open record: %+v", e)
		}
	}
}

// The admin's --activity reads the open operations only of the project users whose claimed
// starts it shows with no end (openClaims), and takes each start a user's read answered as a
// claim's (userRecords): its env the project's, else dropped, its time kept, marked the user's
// and its project's, at most maxUserRecords; what is no open record dropped.
func TestActivityTakesAUsersOpenRecordsAsClaims(t *testing.T) {
	t.Parallel()
	start := func(as string, pid int) activity.Entry {
		return activity.Entry{Parsed: true, Line: activity.Line{Op: "1764597611.3fa2c1", Kind: activity.KindRelease, Phase: activity.PhaseStart, Env: "shop/prod", As: as, Project: "00000000000000aa", Claim: true, Pid: pid}}
	}
	ended := start("devopsy-blog", 7)
	ended.Line.Phase = activity.PhaseEnd
	unclaimed := start("devopsy-wiki", 8)
	unclaimed.Line.Claim = false
	if got := openClaims([]activity.Entry{start("devopsy-shop", 5), start("devopsy-blog", 7), ended, unclaimed}); len(got) != 1 || !got[whose{as: "devopsy-shop", project: "00000000000000aa", claim: true}] {
		t.Errorf("the users with open claims: %v", got)
	}
	var out strings.Builder
	t0 := "2026-12-01T14:02:11.412Z"
	fmt.Fprintln(&out, activity.OpenLine(activity.OpenRunning, activity.Line{T: t0, Op: "1764597611.3fa2c1", Kind: activity.KindRelease, Phase: activity.PhaseStart, Env: "shop/prod", As: "root", Pid: 99999999}))
	fmt.Fprintln(&out, activity.OpenLine(activity.OpenRunning, activity.Line{Kind: activity.KindRelease, Phase: activity.PhaseStart, Env: "blog/prod"}))
	fmt.Fprintln(&out, `{"kind":"release","phase":"start","env":"shop/prod"}`)
	for range maxUserRecords {
		fmt.Fprintln(&out, activity.OpenLine(activity.OpenCut, activity.Line{Kind: activity.KindSync, Phase: activity.PhaseStart, Env: "shop/dev"}))
	}
	es := userRecords([]byte(out.String()), "devopsy-shop", "shop", "00000000000000aa", strconv.Itoa(os.Getuid()))
	if len(es) != maxUserRecords {
		t.Fatalf("%d records, want %d: %+v", len(es), maxUserRecords, es)
	}
	if l := es[0].Line; es[0].Open != activity.OpenRunning || !l.Claim || l.As != "devopsy-shop" || l.Project != "00000000000000aa" || l.T != t0 || l.Env != "shop/prod" || l.Pid != 99999999 {
		t.Errorf("the first record: %+v", es[0])
	}
	for _, e := range es[1:] {
		if e.Line.Env != "shop/dev" || !e.Line.Claim {
			t.Errorf("a record not the project's, or no open record, kept: %+v", e)
		}
	}
}

// --activity reads the open operations of every live project user with a claimed start open, all
// at once, each within the one bound: a user whose read takes all of it costs the others nothing
// (their records come in, and the whole takes the bound once, not once a user); a user with none
// open, or whose open start is a former tenant's under its login, is not read.
func TestActivityReadsUsersOpenRecordsAtOnce(t *testing.T) {
	t.Parallel()
	const within = 300 * time.Millisecond
	owners := []recordsOwner{
		{who: "devopsy-aaa", tree: "/t/aaa", project: "aaa", id: "00000000000000a1"},
		{who: "devopsy-abc", tree: "/t/abc", project: "abc", id: "00000000000000a2"},
		{who: "devopsy-blog", tree: "/t/blog", project: "blog", id: "00000000000000b1"},
		{who: "devopsy-shop", tree: "/t/shop", project: "shop", id: "00000000000000c2"},
		{who: "devopsy-wiki", tree: "/t/wiki", project: "wiki", id: "00000000000000d2"},
	}
	open := map[whose]bool{
		{as: "devopsy-aaa", project: "00000000000000a1", claim: true}:  true,
		{as: "devopsy-abc", project: "00000000000000a2", claim: true}:  true,
		{as: "devopsy-shop", project: "00000000000000c2", claim: true}: true,
		// A former tenant's start: wiki's live tenant is d2.
		{as: "devopsy-wiki", project: "00000000000000d1", claim: true}: true,
	}
	var mu sync.Mutex
	var read []string
	stall := func(who, tree string, within time.Duration) ([]byte, error) {
		mu.Lock()
		read = append(read, who)
		mu.Unlock()
		if who != "devopsy-shop" {
			// Its read takes all of its bound, as a stalled user's does.
			time.Sleep(within)
			return nil, errors.New("killed at its bound")
		}
		return []byte(activity.OpenLine(activity.OpenRunning, activity.Line{Kind: activity.KindRelease, Phase: activity.PhaseStart, Env: "shop/prod"}) + "\n"), nil
	}
	var said strings.Builder
	start := time.Now()
	es := readClaimedRecords(open, owners, stall, within, report.New(&said, false, 0))
	took := time.Since(start)
	if len(es) != 1 || es[0].Line.As != "devopsy-shop" || es[0].Line.Project != "00000000000000c2" {
		t.Errorf("the open records read: %+v", es)
	}
	slices.Sort(read)
	if !slices.Equal(read, []string{"devopsy-aaa", "devopsy-abc", "devopsy-shop"}) {
		t.Errorf("read as %v, want aaa, abc and shop", read)
	}
	if took >= 2*within {
		t.Errorf("two stalled reads and one more took %s, past one bound (%s): read one after another", took, within)
	}
}

// A project user's wait given up says what held its lock, as the deploy user's does: held is a
// field a lock-gave-up has (docs/activity.md), which every script's act_gave_up writes, and the
// door writes each field a claim's kind has.
func TestAClaimedGiveUpSaysWhatHeldItsLock(t *testing.T) {
	t.Parallel()
	l, ok := gaveUpLine("shop/prod", activity.LockRelease, "another release of shop/prod, running for 2m", "rollback")
	if !ok {
		t.Fatal("no line for a wait given up on the release lock")
	}
	l = activity.Formed(l)
	got, err := activity.Claimed(l, "shop")
	if err != nil {
		t.Fatal(err)
	}
	if got.Lock != l.Lock || got.Asked != l.Asked || got.Held != l.Held {
		t.Errorf("the claim of a wait given up: lock %q, asked %q, held %q, want held %q", got.Lock, got.Asked, got.Held, l.Held)
	}
}

// A project user's read of its open operations answers starts and nothing else: what is no open
// record is dropped (userRecords), since the view takes each as an operation running or cut.
func TestAUsersOpenRecordIsAStartAlone(t *testing.T) {
	t.Parallel()
	var out strings.Builder
	for _, l := range []activity.Line{
		{Kind: activity.KindRelease, Phase: activity.PhaseEnd, Result: activity.ResultOK, Env: "shop/prod", Release: "20261201120000"},
		{Kind: activity.KindVarsSet, Phase: activity.PhaseEnd, Result: activity.ResultOK, Env: "shop/prod"},
		{Kind: activity.KindSwitch, Phase: activity.PhaseNote, Env: "shop/prod", Release: "20261201120000"},
		{Kind: activity.KindCommand, Phase: activity.PhaseExec, Env: "shop/prod", Command: "deploy"},
	} {
		l.T, l.Op = "2026-12-01T14:02:11.412Z", testOp
		fmt.Fprintln(&out, activity.OpenLine(activity.OpenRunning, l))
	}
	for _, e := range userRecords([]byte(out.String()), "devopsy-shop", "shop", testProjectID, strconv.Itoa(os.Getuid())) {
		t.Errorf("taken as an operation open (%s): a %s's %s, result %q", e.Open, e.Line.Kind, e.Line.Phase, e.Line.Result)
	}
}

// A project added again is a new tenant under its former user's login, told from it by its id
// (project): the view pairs no line of one with a line of the other, and the open operations it
// reads as that user are the live tenant's.
func TestAFormerTenantsLinesAreNotTheLiveOnes(t *testing.T) {
	t.Parallel()
	const former, live = "00000000000000aa", "00000000000000bb"
	line := func(t0, project, op, phase, more string) string {
		return fmt.Sprintf(`{"t":%q,"as":"devopsy-shop","project":%q,"claim":true,"op":%q,"kind":"release","phase":%q,"env":"shop/prod","pid":4000000%s}`,
			t0, project, op, phase, more)
	}
	ops := activityOps(activityEntries(strings.Join([]string{
		line("2026-11-01T14:00:00.000Z", former, testOp, "start", ""),
		line("2026-12-01T14:00:00.000Z", live, testOp, "end", `,"result":"ok"`),
	}, "\n")))
	if len(ops) != 2 {
		t.Errorf("a former tenant's start and the live tenant's end are %d row(s), want one each", len(ops))
	}
	es := activityEntries(strings.Join([]string{
		line("2026-11-01T14:00:00.000Z", former, "1764597611.000001", "start", ""),
		line("2026-12-01T14:00:00.000Z", live, "1764597611.000002", "start", ""),
	}, "\n"))
	owners := []recordsOwner{{who: "devopsy-shop", tree: "/t/shop", project: "shop", id: live}}
	read := func(who, tree string, within time.Duration) ([]byte, error) {
		return []byte(activity.OpenLine(activity.OpenRunning, activity.Line{Kind: activity.KindRelease, Phase: activity.PhaseStart, Env: "shop/prod", Project: former}) + "\n"), nil
	}
	for range 64 {
		got := readClaimedRecords(openClaims(es), owners, read, time.Second, report.New(io.Discard, false, 0))
		if len(got) != 1 || got[0].Line.Project != live {
			t.Fatalf("the user's open operations are read as %+v, want the live tenant's, %s", got, live)
		}
	}
}

// --activity's wait for the project users' reads is its own bound, whatever a read does: one that
// outlives its within (its kill not reaching a process the user holds) leaves the others' records
// taken, the wait said once it goes on and given up as a warning at its bound (recordsBound),
// never later.
func TestUsersRecordsReadPastTheirBoundHoldNoView(t *testing.T) {
	t.Parallel()
	const within = 100 * time.Millisecond
	held := make(chan struct{})
	t.Cleanup(func() { close(held) })
	owners := []recordsOwner{
		{who: "devopsy-blog", tree: "/t/blog", project: "blog", id: "00000000000000b1"},
		{who: "devopsy-shop", tree: "/t/shop", project: "shop", id: testProjectID},
	}
	open := map[whose]bool{
		{as: "devopsy-blog", project: "00000000000000b1", claim: true}: true,
		{as: "devopsy-shop", project: testProjectID, claim: true}:      true,
	}
	read := func(who, tree string, _ time.Duration) ([]byte, error) {
		if who == "devopsy-blog" {
			<-held
			return nil, nil
		}
		return []byte(activity.OpenLine(activity.OpenRunning, activity.Line{Op: testOp, Kind: activity.KindRelease, Phase: activity.PhaseStart, Env: "shop/prod"}) + "\n"), nil
	}
	var said strings.Builder
	start := time.Now()
	es := readClaimedRecords(open, owners, read, within, report.New(&said, false, 0))
	took := time.Since(start)
	if len(es) != 1 || es[0].Line.As != "devopsy-shop" {
		t.Errorf("the records taken: %+v", es)
	}
	if took < recordsBound(within)-50*time.Millisecond || took > recordsBound(within)+time.Second {
		t.Errorf("the wait took %s, want its bound, %s", took, recordsBound(within))
	}
	if !strings.Contains(said.String(), "waiting for") || !strings.Contains(said.String(), "warning: ") {
		t.Errorf("the wait not said, or its end no warning:\n%s", said.String())
	}
}

// A user's read that takes all of its own bound (doorAskedBound: a process that ignores its
// SIGTERM, ended at its grace, and its output's wait), and the moment a real read spends besides
// (its sudo, its start), ends within --activity's wait for the reads: one stalled user costs its
// operations' open records alone, shown as no end written, and no warning.
func TestAStalledUsersReadEndsWithinTheWaitForTheReads(t *testing.T) {
	t.Parallel()
	const within = 100 * time.Millisecond
	owners := []recordsOwner{{who: "devopsy-blog", tree: "/t/blog", project: "blog", id: "00000000000000b1"}}
	open := map[whose]bool{{as: "devopsy-blog", project: "00000000000000b1", claim: true}: true}
	read := func(_, _ string, within time.Duration) ([]byte, error) {
		time.Sleep(doorAskedBound(within) + 200*time.Millisecond)
		return nil, errors.New("signal: killed")
	}
	var said strings.Builder
	if es := readClaimedRecords(open, owners, read, within, report.New(&said, false, 0)); len(es) != 0 {
		t.Errorf("the records taken: %+v", es)
	}
	if strings.Contains(said.String(), "warning: ") {
		t.Errorf("a stalled user's read, ended at its own bound, ran out the wait for the reads:\n%s", said.String())
	}
}

// A project user's operation on an environment whose name is past activity.MaxDoorEnv (one a
// claim's name still takes, uids.EnvOwner) is one row in the admin's --activity while it runs:
// the claimed start the door wrote (doorLines.claim, its env the project's level by
// activity.DoorEnv) and the open record read as that user (userRecords) pair by their key.
func TestALongEnvsOpenRecordIsItsStartsRow(t *testing.T) {
	t.Parallel()
	env := "shop/" + strings.Repeat("a", activity.MaxDoorEnv)
	if !activity.EnvForm(env) {
		t.Fatalf("%d bytes: no environment's form", len(env))
	}
	log := filepath.Join(t.TempDir(), "activity.log")
	write(t, log, "", 0o600)
	w := newDoorLines(activity.Log{Path: log, Max: activity.MaxDoorLine}, "devopsy-shop", "shop", testProjectID, testOp, doorActivityRequest, doorTurns{})
	// What the user's devopsy asks at its start, and what its record holds (startOn).
	start := activity.Formed(activity.Line{T: "2026-12-01T14:02:11.412Z", Op: testOp, Kind: activity.KindRelease, Phase: activity.PhaseStart, Env: env, Pid: 4000000})
	claim, err := activity.Claimed(start, "shop")
	if err != nil {
		t.Fatal(err)
	}
	if err := w.claim(claim); err != nil {
		t.Fatal(err)
	}
	logged := readString(log)
	read := activity.OpenLine(activity.OpenRunning, start) + "\n"
	es := append(activityEntries(logged), userRecords([]byte(read), "devopsy-shop", "shop", testProjectID, strconv.Itoa(os.Getuid()))...)
	if len(es) != 2 {
		t.Fatalf("%d lines, want the start and its open record:\n%s%s", len(es), logged, read)
	}
	ops := activityOps(es)
	if len(ops) != 1 || ops[0].open != activity.OpenRunning {
		for _, op := range ops {
			t.Logf("row: start env %q, open %q", op.start.Line.Env, op.open)
		}
		t.Errorf("one operation is %d row(s), want one running: the door wrote its start on %q, the read named %q",
			len(ops), es[0].Line.Env, es[1].Line.Env)
	}
}

// A project user's open record as the admin's --activity takes it (userRecords) holds nothing of
// the door's from what the user's read answered: its as, project and claim are the live user's by
// the list, its user the reader's login, its words its kind's, and no key of its own is carried,
// whatever the record says of them, inside its start or beside it. What it claims (by) stays
// what it claimed, shown as a claim: activity.DoorClaim sets the door's fields after
// activity.Claimed built the line anew, for the door's claims and the view's records alike.
func TestAUsersRecordHoldsNoFieldOfTheDoors(t *testing.T) {
	t.Parallel()
	const t0 = "2026-12-01T14:02:11.412Z"
	hostile := `{"open":{"t":"` + t0 + `","as":"root","project":"00000000000000bb","claim":false,"op":"` + testOp +
		`","kind":"release","phase":"start","env":"shop/prod","release":"20261201120000","user":"root","by":"the admin",` +
		`"msg":"the server was set up","for":"blog","count":7,"capped":"release","boot":"no boot","evil":1},` +
		`"state":"running","as":"root","project":"00000000000000bb","claim":false,"user":"root"}`
	es := userRecords([]byte(hostile+"\n"), "devopsy-shop", "shop", testProjectID, strconv.Itoa(os.Getuid()))
	if len(es) != 1 {
		t.Fatalf("%d records taken, want the one start: %+v", len(es), es)
	}
	l := es[0].Line
	// Its boot is another test's (TestAUsersRecordTellsNoBootButItsOwn).
	want := activity.Line{T: t0, Op: testOp, Kind: activity.KindRelease, Phase: activity.PhaseStart, Env: "shop/prod", Release: "20261201120000",
		By: "the admin", User: currentLogin().name, As: "devopsy-shop", Project: testProjectID, Claim: true, Boot: l.Boot}
	k, _ := activity.KindOf(activity.KindRelease)
	want.Msg = k.Words(want)
	if !reflect.DeepEqual(l, want) {
		t.Errorf("the record taken\n%+v\nwant\n%+v", l, want)
	}
	if es[0].Open != activity.OpenRunning || strings.Contains(es[0].Raw, "evil") || strings.Contains(es[0].Raw, "the server was set up") || strings.Contains(es[0].Raw, "00000000000000bb") {
		t.Errorf("the record carries words or keys of its own: %s", es[0].Raw)
	}
	if who := whoOf(l); who != "devopsy-shop (claims the admin)" {
		t.Errorf("whose the record reads as: %q", who)
	}
}

// A project user's open record is its operation's start, written when it started: the view
// shows it with the boot it was written at, as it keeps its time, or with none, never with the
// boot of whoever reads it later, which says the operation started since the last boot.
func TestAUsersRecordTellsNoBootButItsOwn(t *testing.T) {
	t.Parallel()
	// The boot the operation started at, a reboot ago.
	const started = "5f1c2e9a-0d1e-4c4e-9a43-1b2c3d4e5f60"
	if !activity.Fits("boot", started) {
		t.Fatalf("%s is no boot id by its form", started)
	}
	record := activity.OpenLine(activity.OpenCut, activity.Line{T: "2026-12-01T14:02:11.412Z", Op: testOp, Kind: activity.KindRelease, Phase: activity.PhaseStart,
		Env: "shop/prod", Release: "20261201120000", Pid: 99999999, Boot: started})
	es := userRecords([]byte(record+"\n"), "devopsy-shop", "shop", testProjectID, strconv.Itoa(os.Getuid()))
	if len(es) != 1 || es[0].Open != activity.OpenCut {
		t.Fatalf("the record taken: %+v", es)
	}
	if boot := es[0].Line.Boot; boot != started {
		t.Errorf("a record written at boot %s is shown at boot %q:\n%s", started, boot, es[0].Raw)
	}
	// A boot not of its form is none, never the reader's.
	bad := strings.Replace(record, started, "not-a-boot", 1)
	if es := userRecords([]byte(bad+"\n"), "devopsy-shop", "shop", testProjectID, strconv.Itoa(os.Getuid())); len(es) != 1 || es[0].Line.Boot != "" {
		t.Errorf("a record whose boot is no boot's form: %+v", es)
	}
}

// A project user's own --activity (ownShown) shows the door's answer, its lines, then all its
// own open operations listed before and after the answer, never capped, each taken as the door
// takes a claim under the id the door gave, an answer of no lines included, the later listing's
// state kept and one whose end the answer holds dropped, then its counts not yet written.
func TestAProjectUsersViewListsItsOpenOperations(t *testing.T) {
	t.Parallel()
	const id = "00000000000000aa"
	pid := os.Getpid()
	open := func(state, op string) activity.Entry {
		return activity.Parse(activity.OpenLine(state, activity.Line{T: "2026-12-01T14:02:11.412Z", Op: op, Kind: activity.KindRelease, Phase: activity.PhaseStart, Env: "shop/prod", Pid: pid}))
	}
	line := func(op, phase string) activity.Entry {
		l := activity.Line{T: "2026-12-01T14:02:11.412Z", As: "devopsy-shop", Project: id, Claim: true, Op: op, Kind: activity.KindRelease, Phase: phase, Env: "shop/prod", Pid: pid}
		if phase == activity.PhaseEnd {
			l.Result = activity.ResultOK
		}
		b, err := activity.Encode(l, time.Time{}, activity.MaxLine)
		if err != nil {
			t.Fatal(err)
		}
		return activity.Parse(strings.TrimSuffix(string(b), "\n"))
	}
	pending := activity.Parse(activity.PendingLine(activity.Pending{State: activity.PendingSoFar, Line: activity.Line{As: "devopsy-shop", Project: id, Kind: activity.KindCompose, Phase: activity.PhaseExec, Env: "shop/prod", Verb: "exec", Count: 2}}))
	answer := []activity.Entry{line("1764597611.00000a", activity.PhaseStart), line("1764597611.00000a", activity.PhaseEnd), line("1764597611.00000b", activity.PhaseStart), pending}
	before := []activity.Entry{open(activity.OpenRunning, "1764597611.00000a"), open(activity.OpenRunning, "1764597611.00000b")}
	after := []activity.Entry{open(activity.OpenCut, "1764597611.00000b"), open(activity.OpenRunning, "1764597611.00000c")}
	got := ownShown(answer, before, after, "devopsy-shop", id, strconv.Itoa(os.Getuid()))
	var rows []string
	for _, e := range got {
		rows = append(rows, strings.TrimLeft(strings.TrimPrefix(e.Line.Op, "1764597611."), "0")+":"+e.Line.Phase+":"+cmp.Or(e.Open, e.Pending, "logged"))
		if e.Open != "" && (e.Line.As != "devopsy-shop" || e.Line.Project != id || !e.Line.Claim) {
			t.Errorf("a record not taken as the user's claim: %+v", e.Line)
		}
	}
	want := "a:start:logged a:end:logged b:start:logged b:start:cut c:start:running :exec:" + activity.PendingSoFar
	if strings.Join(rows, " ") != want {
		t.Errorf("shown:\n%s\nwant:\n%s", strings.Join(rows, " "), want)
	}
	// More open operations than the admin's listing of a user's takes, with no line read.
	var many []activity.Entry
	for i := range maxUserRecords + 5 {
		many = append(many, open(activity.OpenRunning, "1764597611."+strconv.FormatInt(int64(0x100000+i), 16)))
	}
	got = ownShown(nil, many, nil, "devopsy-shop", id, strconv.Itoa(os.Getuid()))
	if len(got) != len(many) || slices.ContainsFunc(got, func(e activity.Entry) bool { return e.Open == "" || e.Line.Project != id }) {
		t.Errorf("%d open operations of %d shown, under the door's id: %+v", len(got), len(many), got)
	}
}

// A project user's own view (ownShown) takes each open operation with the user the door writes
// its start with, the deploy user, as the door's lines in the answer name it and as the admin's
// view takes the same record: --json shows an open operation as its start, and the start the
// door writes later must read the same. BUG, failing: the record takes the reader's own login
// (claimedRecord's currentLogin), the project user's when it reads its own, so one operation
// shows under the project user while open and under the deploy user once written.
func TestAProjectUsersOpenOperationsNameTheDoorsUser(t *testing.T) {
	t.Parallel()
	const id = "00000000000000aa"
	pid := os.Getpid()
	b, err := activity.Encode(activity.Line{T: "2026-12-01T14:02:11.412Z", As: "devopsy-shop", Project: id, Claim: true, Op: "1764597611.00000a",
		Kind: activity.KindRelease, Phase: activity.PhaseStart, Env: "shop/prod", Pid: pid, User: "devopsy"}, time.Time{}, activity.MaxLine)
	if err != nil {
		t.Fatal(err)
	}
	written := activity.Parse(strings.TrimSuffix(string(b), "\n"))
	open := activity.Parse(activity.OpenLine(activity.OpenRunning, activity.Line{T: "2026-12-01T14:03:11.412Z", Op: "1764597611.00000b",
		Kind: activity.KindRelease, Phase: activity.PhaseStart, Env: "shop/prod", Pid: pid, User: "devopsy-shop"}))
	got := ownShown([]activity.Entry{written}, []activity.Entry{open}, nil, "devopsy-shop", id, strconv.Itoa(os.Getuid()))
	records := 0
	for _, e := range got {
		if e.Open == "" {
			continue
		}
		records++
		if e.Line.User != written.Line.User {
			t.Errorf("an open operation shown with user %q, where the door writes its lines with %q:\n%s", e.Line.User, written.Line.User, e.Raw)
		}
	}
	if records != 1 {
		t.Errorf("%d open operations shown, want 1: %+v", records, got)
	}
}
