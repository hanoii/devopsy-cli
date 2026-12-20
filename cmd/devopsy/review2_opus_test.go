package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
)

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
