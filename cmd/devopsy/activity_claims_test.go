package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
