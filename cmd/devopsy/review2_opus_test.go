package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// --activity's wait for the project users' reads is its own bound, whatever a read does: one that
// outlives its within (its kill not reaching a process the user holds) leaves the others' records
// taken, the wait said once it goes on and given up as a warning at within and recordsGrace, never
// later. Sound as reviewed.
func TestReview2OpusARecordsReadPastItsBoundHoldsNoView(t *testing.T) {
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
	if took < within+recordsGrace-50*time.Millisecond || took > within+recordsGrace+time.Second {
		t.Errorf("the wait took %s, want its bound, %s", took, within+recordsGrace)
	}
	if !strings.Contains(said.String(), "waiting for") || !strings.Contains(said.String(), "warning: ") {
		t.Errorf("the wait not said, or its end no warning:\n%s", said.String())
	}
}

// A project user's operation on an environment whose name is past activity.MaxDoorEnv (one a
// claim's name still takes, uids.EnvOwner) is one row in the admin's --activity while it runs:
// the claimed start the door wrote (doorLines.claim, its env the project's level by
// activity.DoorEnv) and the open record read as that user (userRecords) pair by their key.
//
// Found in review 2 (a bug, kept failing until fixed): userRecords builds its claim without
// activity.DoorEnv, so the record keeps the environment's whole name and pairs with no start; the
// admin sees the start as one row with no end and the same operation running as another.
func TestReview2OpusALongEnvsOpenRecordIsItsStartsRow(t *testing.T) {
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
