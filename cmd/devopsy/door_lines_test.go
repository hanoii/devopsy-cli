package main

import (
	"bufio"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/pathlock"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/setup"
)

// testProjectID and testOp are the project user's id and the invocation's id a test's door
// writes its lines with.
const (
	testProjectID = "00000000000000aa"
	testOp        = "1764597611.3fa2c1"
)

// doorLineIs says whether l is a line of kind the door wrote for the test's project user
// (doorComposeHelper's writer), on env.
func doorLineIs(l activity.Line, kind, env string) bool {
	return l.Kind == kind && l.Env == env && l.As == "devopsy-shop" && l.Project == testProjectID && l.Op == testOp && l.By == "" && !l.Claim
}

// The door writes a line for what it lets through that changes containers, images or data,
// before the change and from what it checked, never a caller's word: a compose word that is no
// read (its verb, its flags by name, the services the file has, on the environment its
// directory is), none for one that only reads; a down by name, on the environment whose claim
// holds the name; a request that changes something, by its class; an image fetched; and a
// refusal, by what was asked and the refusal's kind. In a helper process (doorComposeHelper), since the door execs
// compose, here the fake docker.
func TestDoorWritesAFactBeforeItsChange(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	doorImageFake(t, dir)
	write(t, filepath.Join(dir, "sudo"), "#!/bin/sh\nshift 5\n[ \"$1\" = real ] || exit 1\nprintf '%s\\n' \"$2\"\n", 0o755)
	private := "registry.example.com/blog/private"
	p1 := fakeManifest(t, dir, plainManifest("private"), private+":1")
	log := filepath.Join(dir, "activity.log")
	run := func(env ...string) (string, []activity.Line) {
		write(t, log, "", 0o600)
		c := exec.Command(os.Args[0], "-test.run", "^$")
		c.Env = append(append(os.Environ(), "DEVOPSY_TEST_DOOR_COMPOSE="+dir, "DEVOPSY_TEST_DOOR_ACTIVITY="+log, "DEVOPSY_TEST_DOOR_LOG="+filepath.Join(dir, "refused.log"),
			"PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH")), env...)
		out, _ := c.CombinedOutput()
		return string(out), activityLinesAt(t, log)
	}
	// The first start fetches its image, a line of its own before it, the reference as asked
	// and the manifest's digest; the next ones find it the project's (the skip), and write none.
	for i, c := range []struct {
		verb, service string
		flags, named  []string
	}{
		{"up -d --wait web", "", []string{"-d", "--wait"}, []string{"web"}},
		{"run --rm -e X=1 web nope", "web", []string{"--rm", "-e"}, nil},
		{"down --volumes", "", []string{"--volumes"}, nil},
	} {
		out, ls := run("DEVOPSY_TEST_DOOR_VERB="+c.verb, "DEVOPSY_TEST_DOOR_ASKED="+strings.Fields(c.verb)[0])
		if i == 0 && len(ls) > 0 {
			if f := ls[0]; !doorLineIs(f, activity.KindImageFetch, "shop/prod") || f.Image != private+":1" || f.Digest != p1 {
				t.Errorf("%s: its image fetched: %+v", c.verb, f)
			}
			ls = ls[1:]
		}
		if !strings.Contains(out, "ARGS: compose ") || len(ls) != 1 || !doorLineIs(ls[0], activity.KindCompose, "shop/prod") ||
			ls[0].Verb != strings.Fields(c.verb)[0] || !slices.Equal(ls[0].Flags, c.flags) || ls[0].Service != c.service || !slices.Equal(ls[0].Changed, c.named) {
			t.Errorf("%s: the door's lines %+v, want one compose line of its verb, flags %q and services %q:\n%s", c.verb, ls, c.flags, append(c.named, c.service), out)
		}
	}
	if out, ls := run("DEVOPSY_TEST_DOOR_VERB=ps -a"); !strings.Contains(out, "ARGS: compose ") || len(ls) != 0 {
		t.Errorf("a read wrote %+v:\n%s", ls, out)
	}
	if out, ls := run("DEVOPSY_TEST_DOOR_DOWN=-v", "DEVOPSY_TEST_DOOR_ASKED=down"); !strings.Contains(out, "ARGS: compose -p shop-prod down -v") || len(ls) != 1 ||
		!doorLineIs(ls[0], activity.KindCompose, "shop/prod") || ls[0].Verb != "down" || !slices.Equal(ls[0].Flags, []string{"-v"}) {
		t.Errorf("a down by name wrote %+v:\n%s", ls, out)
	}
	volume := "volume create --label com.docker.compose.project=shop-prod --label com.docker.compose.volume=db shop-prod_db"
	if out, ls := run("DEVOPSY_TEST_DOOR_REQUEST="+volume, "DEVOPSY_TEST_DOOR_ASKED=request"); len(ls) != 1 || !doorLineIs(ls[0], activity.KindDoorRequest, "shop/prod") || ls[0].What != activity.DoorVolumeMade {
		t.Errorf("a volume made wrote %+v:\n%s", ls, out)
	}
	if out, ls := run("DEVOPSY_TEST_DOOR_REQUEST=version", "DEVOPSY_TEST_DOOR_ASKED=request"); len(ls) != 0 {
		t.Errorf("a read request wrote %+v:\n%s", ls, out)
	}
	out, ls := run("DEVOPSY_TEST_DOOR_VERB=up --pull always", "DEVOPSY_TEST_DOOR_ASKED=up")
	if len(ls) != 1 || !doorLineIs(ls[0], activity.KindDoorRefused, "shop/prod") || ls[0].Asked != "up" || ls[0].Exit == nil || *ls[0].Exit != doorAskRefused || strings.Contains(out, "ARGS: compose ") {
		t.Errorf("a refusal wrote %+v:\n%s", ls, out)
	}
	// A vet that failed: the refusal's line by the vet, of the kind that kept the door from
	// telling, with its code, then the code said for the admin, a line of its own: a refusal is
	// recorded before it is said.
	vet := filepath.Join(dir, "vet")
	write(t, vet, "#!/bin/sh\ncat >/dev/null\nexit 9\n", 0o755)
	file := `{"name":"shop-prod","services":{"web":{"image":"` + private + `:1","user":"10001:10001","security_opt":["no-new-privileges"],"labels":{"vetted.x":"1"}}}}`
	out, ls = run("DEVOPSY_TEST_DOOR_VERB=up -d", "DEVOPSY_TEST_DOOR_ASKED=up", "DEVOPSY_TEST_DOOR_FILE="+file, "DEVOPSY_TEST_DOOR_VET="+vet, "DEVOPSY_TEST_DOOR_GENERATIONS="+filepath.Join(dir, "door"))
	if len(ls) != 2 || !doorLineIs(ls[1], activity.KindAdminCode, "shop/prod") || ls[1].Code != report.VetFailed.ID ||
		!doorLineIs(ls[0], activity.KindDoorRefused, "shop/prod") || ls[0].What != activity.DoorRefusedVet || ls[0].Code != report.VetFailed.ID || ls[0].Exit == nil || *ls[0].Exit != doorCouldNotTell {
		t.Errorf("a vet that failed wrote %+v:\n%s", ls, out)
	}
}

// A sync's key the door adds is a line of its own: the sync's id as its op, the environment its
// directory is by its words and the claims, and the key's fingerprint, never its options or
// comment.
func TestDoorWritesASyncKeyAdded(t *testing.T) {
	t.Parallel()
	log := filepath.Join(t.TempDir(), "activity.log")
	write(t, log, "", 0o600)
	_, pub, err := remote.NewSyncKey()
	if err != nil {
		t.Fatal(err)
	}
	tree := "/home/devopsy-shop/shop"
	side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", Tree: tree}, claims: testShopClaims}
	side.writer = newDoorLines(activity.Log{Path: log, Max: activity.MaxDoorLine}, "devopsy-shop", "shop", testProjectID, testOp, "sync-key", doorTurns{})
	line, err := remote.SyncKeyLine("/usr/local/bin/devopsy", "1762600000.00000a", tree+"/prod", "vm2:prod", false, strings.Fields(pub)[1], time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if err := side.syncKeyFact("1762600000.00000a", tree+"/prod", line); err != nil {
		t.Fatal(err)
	}
	k, _ := remote.ParseAuthorizedKey(line)
	fp, _ := k.Fingerprint()
	ls := activityLinesAt(t, log)
	if len(ls) != 1 || ls[0].Kind != activity.KindSyncKeyAdded || ls[0].Op != "1762600000.00000a" || ls[0].Env != "shop/prod" || ls[0].Key != fp || ls[0].Result != activity.ResultOK || ls[0].Comment != "" || ls[0].As != "devopsy-shop" {
		t.Errorf("a sync's key added wrote %+v", ls)
	}
}

// A code the door says for the admin is a line: a verdict's (a vet's, the labels' check) the
// request's, through its writer, none before begin read the id; a condition of the server's
// (doorServerCodes) the server's, with no as, whenever it is said. A wait the door gave up is
// the request's line, the lock by its name and what was asked, on the request's environment.
func TestDoorWritesWhatItSaysAndGivesUp(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	userLog, serverLog := filepath.Join(dir, "user.log"), filepath.Join(dir, "server.log")
	write(t, userLog, "", 0o600)
	write(t, serverLog, "", 0o600)
	w := newDoorLines(activity.Log{Path: userLog, Max: activity.MaxDoorLine}, "devopsy-shop", "shop", testProjectID, testOp, "up", doorTurns{})
	server := func() *doorLines {
		return &doorLines{log: activity.Log{Path: serverLog}, turns: doorTurns{dir: filepath.Join(dir, ".server"), who: activity.DoorWho{Server: true}, once: true}}
	}
	doorCodeSaidOn(server, w, report.VetFailed)
	doorCodeSaidOn(server, nil, report.VetFailed)
	doorCodeSaidOn(server, w, report.DoorRecordsUnwritten)
	doorCodeSaidOn(server, nil, report.DoorConfigUnread)
	doorGaveUp(w, activity.LockProjectUsers, "another rewrite of the live project users' list", "")
	user := activityLinesAt(t, userLog)
	if len(user) != 2 || !doorLineIs(user[0], activity.KindAdminCode, "shop/") || user[0].Code != report.VetFailed.ID ||
		!doorLineIs(user[1], activity.KindLockGaveUp, "shop/") || user[1].Lock != activity.LockProjectUsers || user[1].Asked != "up" {
		t.Errorf("the request's lines: %+v", user)
	}
	codes := []string{}
	for _, l := range activityLinesAt(t, serverLog) {
		if l.Kind != activity.KindAdminCode || l.As != "" || l.Project != "" {
			t.Errorf("a server's line: %+v", l)
		}
		codes = append(codes, l.Code)
	}
	if !slices.Equal(codes, []string{report.DoorRecordsUnwritten.ID, report.DoorConfigUnread.ID}) {
		t.Errorf("the server's codes: %q", codes)
	}
}

// A request's line waits its turn under its project's lock, announced and bounded: held past the
// bound, a fact's request is refused with nothing changed, the wait ran out, and no line, its
// refusal in refused.log alone; a refusal's own line is left out, counted in no file of the
// server's, and the wait leaves the project's mark. Let go, the same request is served, the
// mark's lock-gave-up written before its line and the mark removed, and a request that waited
// says its wait only once the lock is let go. In a helper process (doorComposeHelper), since the door execs compose.
func TestDoorWaitsItsTurn(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	doorImageFake(t, dir)
	write(t, filepath.Join(dir, "sudo"), "#!/bin/sh\nshift 5\n[ \"$1\" = real ] || exit 1\nprintf '%s\\n' \"$2\"\n", 0o755)
	fakeManifest(t, dir, plainManifest("private"), "registry.example.com/blog/private:1")
	log := filepath.Join(dir, "activity.log")
	refused := filepath.Join(dir, "refused.log")
	// run runs a request, at calls each line it says as it says it.
	run := func(at func(line string), env ...string) (int, string, []activity.Line) {
		write(t, log, "", 0o600)
		c := exec.Command(os.Args[0], "-test.run", "^$")
		c.Env = append(append(os.Environ(), "DEVOPSY_TEST_DOOR_COMPOSE="+dir, "DEVOPSY_TEST_DOOR_ACTIVITY="+log, "DEVOPSY_TEST_DOOR_LOG="+refused,
			"DEVOPSY_TEST_DOOR_TURN_BOUND=1s", "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH")), env...)
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		c.Stdout, c.Stderr = w, w
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		w.Close()
		var out strings.Builder
		sc := bufio.NewScanner(r)
		for sc.Scan() {
			out.WriteString(sc.Text() + "\n")
			if at != nil {
				at(sc.Text())
			}
		}
		_ = c.Wait()
		r.Close()
		return c.ProcessState.ExitCode(), out.String(), activityLinesAt(t, log)
	}
	turns := filepath.Join(dir, "turns", testProjectID)
	if err := os.MkdirAll(turns, 0o700); err != nil {
		t.Fatal(err)
	}
	hold, err := pathlock.Take(filepath.Join(turns, "lock"), "test", syscall.LOCK_EX, nil)
	if err != nil {
		t.Fatal(err)
	}
	code, out, ls := run(nil, "DEVOPSY_TEST_DOOR_VERB=up -d web", "DEVOPSY_TEST_DOOR_ASKED=up")
	if code != 1 || strings.Contains(out, "ARGS: compose ") || len(ls) != 0 {
		t.Errorf("a fact's turn held: exit %d, lines %+v:\n%s", code, ls, out)
	}
	if b, _ := os.ReadFile(refused); strings.Count(string(b), "\n") != 1 || !strings.Contains(out, "did not end in") {
		t.Errorf("a fact's turn held: refused.log, want one line, and its wait said ran out:\n%s\n%s", b, out)
	}
	code, out, ls = run(nil, "DEVOPSY_TEST_DOOR_VERB=up --pull always", "DEVOPSY_TEST_DOOR_ASKED=up")
	if code != 1 || len(ls) != 0 {
		t.Errorf("a refusal's turn held: exit %d, lines %+v:\n%s", code, ls, out)
	}
	if _, err := os.Stat(log + ".unwritten"); !os.IsNotExist(err) {
		t.Errorf("a line left out for the project's own lock counted in the server's unwritten: %v", err)
	}
	if _, err := os.Stat(filepath.Join(turns, activity.DoorGaveUp)); err != nil {
		t.Errorf("a wait that ran out left no mark: %v", err)
	}
	// Let go once a request waits: served, its line written, its wait said after it.
	code, out, ls = run(func(line string) {
		if strings.Contains(line, "waiting for another request's write") {
			hold.Close()
		}
	}, "DEVOPSY_TEST_DOOR_VERB=up -d web", "DEVOPSY_TEST_DOOR_ASKED=up", "DEVOPSY_TEST_DOOR_TURN_BOUND=1m")
	if code != 0 || !strings.Contains(out, "ARGS: compose ") || len(ls) < 2 || !doorLineIs(ls[len(ls)-1], activity.KindCompose, "shop/prod") {
		t.Errorf("a turn let go: exit %d, lines %+v:\n%s", code, ls, out)
	}
	// The next turn writes the mark's lock-gave-up, before its own line, and removes the mark;
	// the line is the project's, and no request's (below).
	if g := ls[0]; g.Kind != activity.KindLockGaveUp || g.Env != "shop/" || g.As != "devopsy-shop" || g.Project != testProjectID || g.Lock != activity.LockActivity || g.Held != "" {
		t.Errorf("the mark's line: %+v", ls)
	}
	if _, err := os.Stat(filepath.Join(turns, activity.DoorGaveUp)); !os.IsNotExist(err) {
		t.Errorf("the mark kept once its line was written: %v", err)
	}
	if w := strings.Index(out, "waiting for another request's write"); w < 0 || w > strings.Index(out, "ARGS: compose ") {
		t.Errorf("its wait not said, or said after compose ran:\n%s", out)
	}
	// The mark stands for however many waits ran out, none of them the request whose turn
	// writes its line, so the line names no op or pid, as a count's line names none: a reader
	// joining lines by op would find that request giving up on a wait that was another's.
	if g := ls[0]; g.Op != "" || g.Pid != 0 {
		t.Errorf("the mark's line claims the op %q and pid %d of the request that wrote it", g.Op, g.Pid)
	}
}

// A turn whose directory the flush removed while it waited on its lock makes the directory
// again and takes the lock there, within its bound, and writes its line: a lock on a file that
// is gone is no failure, which would let its request through with no line.
func TestDoorTurnMakesItsDirectoryAgain(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	log := filepath.Join(dir, "activity.log")
	write(t, log, "", 0o600)
	turns := filepath.Join(dir, "turns", testProjectID)
	if err := os.MkdirAll(turns, 0o700); err != nil {
		t.Fatal(err)
	}
	hold, err := pathlock.Take(filepath.Join(turns, "lock"), "test", syscall.LOCK_EX, nil)
	if err != nil {
		t.Fatal(err)
	}
	said := &lockedBuffer{}
	w := newDoorLines(activity.Log{Path: log, Max: activity.MaxDoorLine}, "devopsy-shop", "shop", testProjectID, testOp, "up",
		doorTurns{dir: turns, caps: activity.DoorCapsOf(0), bound: newSharedBound(time.Minute), say: report.New(said, false, 0)})
	done := make(chan error, 1)
	go func() {
		l := w.line(activity.KindCompose)
		l.Verb = "up"
		_, err := w.fact(l)
		done <- err
	}()
	for start := time.Now(); !strings.Contains(said.String(), "waiting for"); time.Sleep(10 * time.Millisecond) {
		if time.Since(start) > startWait {
			t.Fatal("the turn never waited")
		}
	}
	// The flush's removal, under the lock, then the lock let go.
	if err := os.RemoveAll(filepath.Dir(turns)); err != nil {
		t.Fatal(err)
	}
	hold.Close()
	if err := <-done; err != nil {
		t.Fatalf("a turn whose directory went: %v", err)
	}
	if ls := activityLinesAt(t, log); len(ls) != 1 || ls[0].Verb != "up" {
		t.Errorf("its line: %+v", ls)
	}
}

// A fact whose line the log does not take (here an append that fails) refuses what starts
// something or gives access, for now, as a wait that ran out, with nothing changed and the code
// for the admin; and lets through what stops or removes, its line counted unwritten: a full
// disk never keeps a project from stopping, nor lets it act unseen (the stops that are starts:
// TestDoorClassesEveryStopItTakes). In a helper process (doorComposeHelper), since the door execs
// compose.
func TestDoorRefusesAStartItCannotWrite(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	doorImageFake(t, dir)
	write(t, filepath.Join(dir, "sudo"), "#!/bin/sh\nshift 5\n[ \"$1\" = real ] || exit 1\nprintf '%s\\n' \"$2\"\n", 0o755)
	fakeManifest(t, dir, plainManifest("private"), "registry.example.com/blog/private:1")
	log := filepath.Join(dir, "activity.log")
	refused := filepath.Join(dir, "refused.log")
	run := func(taken bool, verb string) (int, string) {
		_ = os.Chmod(log, 0o600)
		write(t, log, "", 0o600)
		if !taken {
			if err := os.Chmod(log, 0o400); err != nil {
				t.Fatal(err)
			}
		}
		c := exec.Command(os.Args[0], "-test.run", "^$")
		c.Env = append(os.Environ(), "DEVOPSY_TEST_DOOR_COMPOSE="+dir, "DEVOPSY_TEST_DOOR_ACTIVITY="+log, "DEVOPSY_TEST_DOOR_LOG="+refused,
			"DEVOPSY_TEST_DOOR_VERB="+verb, "DEVOPSY_TEST_DOOR_ASKED="+strings.Fields(verb)[0], "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		out, _ := c.CombinedOutput()
		return c.ProcessState.ExitCode(), string(out)
	}
	unwritten := func() int64 { return activity.UnwrittenCount(log + ".unwritten") }
	refusedForNow := func(verb string) {
		t.Helper()
		code, out := run(false, verb)
		if code == 0 || strings.Contains(out, "ARGS: compose ") ||
			!strings.Contains(out, "devopsy: error: refused for now: the server could not log this request: try again\n") ||
			!strings.Contains(out, report.ActivityUnwritten.ID) {
			t.Errorf("%s with its line not taken (%d), want it refused for now:\n%s", verb, code, out)
		}
	}
	through := func(taken bool, verb string) {
		t.Helper()
		before := unwritten()
		// Through to compose (the fake's own exit aside), its line written or counted unwritten.
		code, out := run(taken, verb)
		if !strings.Contains(out, "ARGS: compose ") {
			t.Errorf("%s with its line taken %v (%d), want it through:\n%s", verb, taken, code, out)
		}
		if !taken && unwritten() <= before {
			t.Errorf("%s with its line not taken, not counted unwritten (%d, was %d)", verb, unwritten(), before)
		}
		if ls := activityLinesAt(t, log); taken && (len(ls) != 1 || ls[0].Kind != activity.KindCompose || ls[0].Verb != strings.Fields(verb)[0]) {
			t.Errorf("%s with its line taken, its line: %+v", verb, ls)
		}
	}
	// The first start fetches its image: refused at that fetch's line, the image not fetched.
	for _, verb := range []string{"up -d web", "start", "exec web true"} {
		refusedForNow(verb)
	}
	if _, out := run(true, "up -d web"); !strings.Contains(out, "ARGS: compose ") {
		t.Fatalf("up with its lines taken:\n%s", out)
	}
	if ls := activityLinesAt(t, log); len(ls) == 0 || ls[0].Kind != activity.KindImageFetch {
		t.Errorf("the image fetched only once its line was taken: %+v", ls)
	}
	for _, verb := range []string{"stop", "down", "rm -f", "kill"} {
		through(false, verb)
	}
}

// A sync's key the door would add with its line not taken is refused, and an action no entry of
// activity's table classes is taken as a start and refused with it, where a stop goes through.
func TestDoorRefusesAKeyAndAnUnclassedAction(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	log := filepath.Join(dir, "activity.log")
	write(t, log, "", 0o400)
	tree := "/home/devopsy-shop/shop"
	side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", Tree: tree}, claims: testShopClaims}
	side.writer = newDoorLines(activity.Log{Path: log, Unwritten: log + ".unwritten", Max: activity.MaxDoorLine}, "devopsy-shop", "shop", testProjectID, testOp, "sync-key",
		doorTurns{dir: filepath.Join(dir, "turns", testProjectID), caps: activity.DoorCapsOf(0)})
	_, pub, err := remote.NewSyncKey()
	if err != nil {
		t.Fatal(err)
	}
	line, err := remote.SyncKeyLine("/usr/local/bin/devopsy", "1762600000.00000a", tree+"/prod", "vm2:prod", false, strings.Fields(pub)[1], time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if err := side.syncKeyFact("1762600000.00000a", tree+"/prod", line); doorKindOf(err) != waitRanOut {
		t.Errorf("a sync's key with its line not taken: %v, want refused as a wait that ran out", err)
	}
	unclassed := side.writer.line(activity.KindCompose)
	unclassed.Verb = "frobnicate"
	if err := side.factFirst(unclassed); doorKindOf(err) != waitRanOut {
		t.Errorf("an unclassed action with its line not taken: %v, want refused", err)
	}
	stop := side.writer.line(activity.KindCompose)
	stop.Verb = "stop"
	if err := side.factFirst(stop); err != nil {
		t.Errorf("a stop with its line not taken: %v, want it through", err)
	}
}

// What a wait for a project's turn says is devopsy's own on the session, proven with its token
// as every line the door says (held while the lock is, heldOut), its bound in whole seconds; and
// a wait that ends within doorTurnQuiet says nothing.
func TestDoorTurnsWaitIsSaidProvenInSeconds(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	log := filepath.Join(dir, "activity.log")
	write(t, log, "", 0o600)
	turns := filepath.Join(dir, "turns", testProjectID)
	if err := os.MkdirAll(turns, 0o700); err != nil {
		t.Fatal(err)
	}
	// The session's stderr as the door writes it: a writer that proves devopsy's own lines.
	session := &lockedBuffer{}
	said := func() string { return readProven([]byte(session.String()), proofToken) }
	w := newDoorLines(activity.Log{Path: log, Max: activity.MaxDoorLine}, "devopsy-shop", "shop", testProjectID, testOp, "up",
		doorTurns{dir: turns, caps: activity.DoorCapsOf(0), say: report.New(newHeldOut(report.Proving(session, proofToken), false), false, 0)})
	turn := func(until func() bool) {
		hold, err := pathlock.Take(filepath.Join(turns, "lock"), "test", syscall.LOCK_EX, nil)
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			l := w.line(activity.KindCompose)
			l.Verb = "up"
			_, err := w.fact(l)
			done <- err
		}()
		for start := time.Now(); !until(); time.Sleep(10 * time.Millisecond) {
			if time.Since(start) > startWait {
				hold.Close()
				t.Fatal("the turn never waited")
			}
		}
		hold.Close()
		if err := <-done; err != nil {
			t.Fatalf("the turn: %v", err)
		}
	}
	// Held a moment: nothing said.
	start := time.Now()
	turn(func() bool { return time.Since(start) > 100*time.Millisecond })
	if session.String() != "" {
		t.Errorf("a wait that ended soon said:\n%s", session.String())
	}
	// Held until it says it waits.
	turn(func() bool { return strings.Contains(said(), "waiting for") })
	got := said()
	if want := "[P:devopsy: waiting for another request's write to the server's activity log, up to 10 seconds]"; !strings.Contains(got, want) {
		t.Errorf("the wait's start, want %s:\n%s", want, got)
	}
	if !strings.Contains(got, "[P:devopsy: done waiting for another request's write") {
		t.Errorf("the wait's end not proven:\n%s", got)
	}
	// Nothing of devopsy's is left outside a proven line.
	plain := got
	for {
		i := strings.Index(plain, "[P:")
		j := strings.Index(plain[max(i, 0):], "]")
		if i < 0 || j < 0 {
			break
		}
		plain = plain[:i] + plain[i+j+1:]
	}
	if strings.Contains(plain, report.Prefix) {
		t.Errorf("lines of the wait reach the session with no proof:\n%s", plain)
	}
}

// --server-info says W0016 for the door while a project user's sign is there (named by its login
// where the live users' list names it, the server's own lines' left out) and while the door's
// turns' directory takes no file, which no sign can record; nothing while neither.
func TestDoorTurnsReadSaysW0016(t *testing.T) {
	t.Parallel()
	doorDir := t.TempDir()
	dir := filepath.Join(doorDir, "activity")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if got, users, refused := doorTurnsRead(nil, doorDir); got != "" || users != nil || refused != "" {
		t.Errorf("with no sign: %q %q %q", got, users, refused)
	}
	write(t, door.LiveUsersOf(doorDir), "devopsy-shop shop "+testProjectID+"\n", 0o600)
	for _, name := range []string{testProjectID, activity.DoorServerTurns} {
		write(t, filepath.Join(dir, name+activity.DoorSignSuffix), "", 0o600)
	}
	got, users, refused := doorTurnsRead(nil, doorDir)
	if got != dir || strings.Join(users, " ") != "devopsy-shop" || refused != "" {
		t.Errorf("with a sign: %q %q %q", got, users, refused)
	}
	es := setupItems(setup.Facts{Activity: &setup.ActivityFact{DoorTurns: got, DoorUnwritten: users, DoorRefused: "no space left on device"}}, setup.ShowInfo, nil, nil, "")
	said := ""
	for _, e := range es {
		if len(e.Lines) > 0 && e.Lines[0] == report.ActivityUnwritten.Msg() {
			said = strings.Join(e.Lines, "\n")
		}
	}
	if !strings.Contains(said, "devopsy-shop") || !strings.Contains(said, "no space left on device") {
		t.Errorf("the door's W0016, want devopsy-shop and the directory's failure:\n%s", said)
	}
	// Its fix is a disk's only for a disk with no room (doorNoRoom, the log's named as the
	// server has it), else what refuses writes on a disk with room (an immutable log).
	full := func(p string) bool { return p != dir }
	if got := doorNoRoom(dir, "/host/var/lib/devopsy", full); strings.Join(got, " ") != dir {
		t.Errorf("no room in the turns' directory alone: %q", got)
	}
	if got := doorNoRoom(dir, "/host/var/lib/devopsy", func(string) bool { return false }); strings.Join(got, " ") != dir+" "+activity.Dir {
		t.Errorf("no room in either: %q", got)
	}
	if got := doorNoRoom("", "/host/var/lib/devopsy", func(string) bool { return false }); got != nil {
		t.Errorf("nothing said for the door, yet its disks read: %q", got)
	}
	fixOf := func(noRoom []string) string {
		for _, e := range setupItems(setup.Facts{Activity: &setup.ActivityFact{DoorTurns: dir, DoorUnwritten: users, DoorNoRoom: noRoom}}, setup.ShowInfo, nil, nil, "") {
			if len(e.Lines) > 0 && e.Lines[0] == report.ActivityUnwritten.Msg() && len(e.Remedies) == 1 {
				return e.Remedies[0].Text
			}
		}
		return ""
	}
	if f := fixOf([]string{dir}); f != "free the disk that holds "+dir {
		t.Errorf("a disk with no room's fix: %q", f)
	}
	if f := fixOf(nil); strings.Contains(f, "free the disk") || !strings.Contains(f, activity.Path) || !strings.Contains(f, dir) {
		t.Errorf("disks with room, the fix sends to a disk or names neither path: %q", f)
	}
	if os.Getuid() == 0 {
		return
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if _, _, refused := doorTurnsRead(nil, doorDir); refused == "" {
		t.Error("a directory that takes no file not said")
	}
}

// Where the door's turns' directory was never made and a disk keeps it from being made, the door
// refuses a start (its line unwritten) and --server-info says W0016 by the nearest directory
// there is, the door's own. Here that directory takes no file by its mode, as a full disk would.
func TestDoorTurnsReadSaysW0016BeforeAnyTurn(t *testing.T) {
	t.Parallel()
	if os.Getuid() == 0 {
		t.Skip("root writes past a directory's mode")
	}
	doorDir := filepath.Join(t.TempDir(), "door")
	if err := os.MkdirAll(doorDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(doorDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(doorDir, 0o700) })
	log := filepath.Join(t.TempDir(), "activity.log")
	write(t, log, "", 0o600)
	w := newDoorLines(activity.Log{Path: log, Unwritten: log + ".unwritten", Max: activity.MaxDoorLine}, "devopsy-shop", "shop", testProjectID, testOp, "up",
		doorTurns{dir: filepath.Join(doorDir, "activity", testProjectID), caps: activity.DoorCapsOf(0)})
	_, err := w.fact(activity.Line{Kind: activity.KindCompose, Phase: activity.PhaseExec, Env: "shop/prod", Verb: "up"})
	if u := (unkept{}); !errors.As(err, &u) || u.code != report.ActivityUnwritten {
		t.Fatalf("the door's fact with no turns' directory to make: %v, want a line unwritten", err)
	}
	if got, _, refused := doorTurnsRead(nil, doorDir); got != doorDir || refused == "" {
		t.Errorf("--server-info with no turns' directory: %q %q, want the door's own directory and why it takes no file", got, refused)
	}
}

// A turns' directory's owner comes from what names it: a line of the live users' list by its id,
// its caps from the user's entry and its level from the project; a user with no id yet by its
// login; never the directory itself.
func TestDoorOwners(t *testing.T) {
	t.Parallel()
	doorDir := t.TempDir()
	write(t, door.LiveUsersOf(doorDir), "devopsy-shop shop "+testProjectID+"\n", 0o600)
	lines := 40
	d := &remote.Door{Users: map[string]remote.DoorUser{"devopsy-shop": {Project: "shop", ActivityLines: &lines}, "devopsy-blog": {Project: "blog"}}}
	owners, err := doorOwners(d, doorDir)
	if err != nil {
		t.Fatal(err)
	}
	if o := owners[testProjectID]; o.Who != (activity.DoorWho{As: "devopsy-shop", Project: testProjectID}) || o.Caps != activity.DoorCapsOf(40) || o.Level != "shop/" {
		t.Errorf("the listed user's owner: %+v", o)
	}
	if o := owners["devopsy-blog"]; o.Who != (activity.DoorWho{As: "devopsy-blog"}) || o.Caps != activity.DoorCapsOf(0) || o.Level != "blog/" {
		t.Errorf("a user with no id's owner: %+v", o)
	}
	if _, ok := owners["devopsy-shop"]; ok || len(owners) != 2 {
		t.Errorf("the owners: %+v", owners)
	}
}

// doorRunAt runs the door's compose of verb in a helper process (doorComposeHelper) on file, from
// the directory at, and gives its output and the lines the log at log holds after it.
func doorRunAt(t *testing.T, dir, log, file, at, verb string) (string, []activity.Line) {
	t.Helper()
	c := exec.Command(os.Args[0], "-test.run", "^$")
	c.Env = append(os.Environ(), "DEVOPSY_TEST_DOOR_COMPOSE="+dir, "DEVOPSY_TEST_DOOR_ACTIVITY="+log, "DEVOPSY_TEST_DOOR_LOG="+filepath.Join(dir, "refused.log"),
		"DEVOPSY_TEST_DOOR_VERB="+verb, "DEVOPSY_TEST_DOOR_ASKED="+strings.Fields(verb)[0], "DEVOPSY_TEST_DOOR_FILE="+file, "DEVOPSY_TEST_DOOR_DIR="+at,
		"PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, _ := c.CombinedOutput()
	return string(out), activityLinesAt(t, log)
}

// A compose word's line takes its release from the directory its caller ran it from only where
// that directory's name is a release's id (remote.ReleaseIDFormat): a name of the caller's, of any
// length, would take the place of the service an exec enters, which the door checked, in a line
// at the door's cap, and make the execs into every service one key.
func TestALinesReleaseIsOnlyAReleaseID(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	doorImageFake(t, dir)
	write(t, filepath.Join(dir, "sudo"), "#!/bin/sh\nshift 5\n[ \"$1\" = real ] || exit 1\nprintf '%s\\n' \"$2\"\n", 0o755)
	fakeManifest(t, dir, plainManifest("private"), "registry.example.com/blog/private:1")
	service := `{"image":"registry.example.com/blog/private:1","user":"10001:10001","security_opt":["no-new-privileges"]}`
	file := `{"name":"shop-prod","services":{"web":` + service + `,"db":` + service + `}}`
	for _, c := range []struct{ what, release string }{
		{"a release's id", "20261019214911"},
		{"a name of the caller's", strings.Repeat("<", 200)},
	} {
		if remote.ReleaseIDFormat.MatchString(c.release) != (c.what == "a release's id") {
			t.Fatalf("%s: the test's own release name", c.what)
		}
		log := filepath.Join(dir, c.what+".log")
		write(t, log, "", 0o600)
		at := filepath.Join(dir, "prod", "releases", c.release, "code")
		if err := os.MkdirAll(at, 0o755); err != nil {
			t.Fatal(err)
		}
		var execs []activity.Line
		for _, into := range []string{"web", "db"} {
			out, ls := doorRunAt(t, dir, log, file, at, "exec "+into+" true")
			if !strings.Contains(out, "ARGS: compose ") {
				t.Fatalf("%s: exec %s did not go through:\n%s", c.what, into, out)
			}
			execs = nil
			for _, l := range ls {
				if l.Kind == activity.KindCompose && l.Verb == "exec" {
					execs = append(execs, l)
				}
			}
		}
		if len(execs) != 2 || execs[0].Service != "web" || execs[1].Service != "db" {
			t.Errorf("from a directory named for %s, execs into web then db wrote %d lines, of services %q: want one each, naming its service",
				c.what, len(execs), servicesNamed(execs))
		}
	}
}

// servicesNamed are the services ls name, in their order.
func servicesNamed(ls []activity.Line) []string {
	var names []string
	for _, l := range ls {
		names = append(names, l.Service)
	}
	return names
}

// Every spelling of what stops or removes, at the door, with the log taking no write: a stop
// that can run or time something of the caller's (a time typed in any form compose reads it, a
// signal named, a pre_stop hook on any service of the file, whichever one the word names) is
// refused for now, as a start is, and goes through once its line is taken; what only stops or
// removes goes through, by a file or by the project's name alone. In a helper process
// (doorComposeHelper).
func TestDoorClassesEveryStopItTakes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	doorImageFake(t, dir)
	write(t, filepath.Join(dir, "sudo"), "#!/bin/sh\nshift 5\n[ \"$1\" = real ] || exit 1\nprintf '%s\\n' \"$2\"\n", 0o755)
	fakeManifest(t, dir, plainManifest("private"), "registry.example.com/blog/private:1")
	log := filepath.Join(dir, "activity.log")
	service := func(more string) string {
		return `{"image":"registry.example.com/blog/private:1","user":"10001:10001","security_opt":["no-new-privileges"]` + more + `}`
	}
	plain := `{"name":"shop-prod","services":{"web":` + service("") + `,"db":` + service("") + `}}`
	// The hook on another service than the one a word names.
	hooked := `{"name":"shop-prod","services":{"web":` + service("") + `,"db":` + service(`,"pre_stop":[{"command":["true"]}]`) + `}}`
	const byName = ""
	// run asks the door for verb under file, or for a down of the project's name alone with
	// verb's flags (byName), the log taking lines or not: whether compose ran, what the door
	// said and the lines it wrote.
	run := func(taken bool, file, verb string) (bool, string, []activity.Line) {
		t.Helper()
		_ = os.Chmod(log, 0o600)
		write(t, log, "", 0o600)
		if !taken {
			if err := os.Chmod(log, 0o400); err != nil {
				t.Fatal(err)
			}
		}
		c := exec.Command(os.Args[0], "-test.run", "^$")
		c.Env = append(os.Environ(), "DEVOPSY_TEST_DOOR_COMPOSE="+dir, "DEVOPSY_TEST_DOOR_ACTIVITY="+log, "DEVOPSY_TEST_DOOR_LOG="+filepath.Join(dir, "refused.log"),
			"PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		if file == byName {
			c.Env = append(c.Env, "DEVOPSY_TEST_DOOR_DOWN="+verb, "DEVOPSY_TEST_DOOR_ASKED=down")
		} else {
			c.Env = append(c.Env, "DEVOPSY_TEST_DOOR_FILE="+file, "DEVOPSY_TEST_DOOR_VERB="+verb, "DEVOPSY_TEST_DOOR_ASKED="+strings.Fields(verb)[0])
		}
		out, _ := c.CombinedOutput()
		_ = os.Chmod(log, 0o600)
		return strings.Contains(string(out), "ARGS: compose "), string(out), activityLinesAt(t, log)
	}
	for _, c := range []struct {
		what, file string
		through    []string
		forNow     []string
	}{
		{"a file with no hook", plain,
			[]string{"rm -f -s -v", "down --rmi=local"},
			[]string{"stop --timeout=5", "stop web -t 5", "down -t=0", "kill -s=KILL web"}},
		{"a file with a pre_stop hook on db", hooked,
			[]string{"rm -f -v web"},
			[]string{"stop web", "rm -v -s -f", "rm -fsv web"}},
		{"the project's name alone", byName,
			[]string{"-v"},
			[]string{"-t=5"}},
	} {
		for _, verb := range c.through {
			if ran, out, _ := run(false, c.file, verb); !ran {
				t.Errorf("%s: %q with its line not taken, want it through, it only stops or removes:\n%s", c.what, verb, out)
			}
		}
		for _, verb := range c.forNow {
			// Refused for the log's sake, with the code for the admin, and nothing else wrong
			// with it: through once its line is taken, the last one written before compose.
			if ran, out, _ := run(false, c.file, verb); ran || !strings.Contains(out, report.ActivityUnwritten.ID) {
				t.Errorf("%s: %q with its line not taken: compose run %v, want it refused for now with %s:\n%s", c.what, verb, ran, report.ActivityUnwritten.ID, out)
			}
			if ran, out, ls := run(true, c.file, verb); !ran || len(ls) == 0 || ls[len(ls)-1].Kind != activity.KindCompose {
				t.Errorf("%s: %q with its line taken: compose run %v, lines %+v, want it through, its line last:\n%s", c.what, verb, ran, ls, out)
			}
		}
	}
}
