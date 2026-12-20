package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/testfile"
	"github.com/hanoii/devopsy-cli/internal/uids"
)

// vetSide is a door side for running vets alone, saying what it says into said.
func vetSide(t *testing.T, said *bytes.Buffer) *doorSide {
	t.Helper()
	return &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", Space: filepath.Join(t.TempDir(), "space")}, log: report.New(said, false, 0)}
}

// The door names a vet by its label in what it says: a namespace's labels, or one key's label.
func TestVetWhatNamesItsLabel(t *testing.T) {
	t.Parallel()
	if got := vetWhat("traefik.*"); got != "this server's check of the project's traefik.* labels" {
		t.Errorf("a namespace's vet: %q", got)
	}
	if got := vetWhat("autoheal"); got != "this server's check of the project's autoheal label" {
		t.Errorf("a key's vet: %q", got)
	}
}

// A vet's exit says its verdict, and a judge's exit its kind: 0 allows; 1 is the project's
// refusal, doorAskRefused, which the door ends with a line of its own built from the vet's
// label, its count when the vet printed a problems line, saying that nothing would start, or at
// a start that nothing started; 3 is a refusal for now, doorForNow, the door's line saying to try
// again; 2, any other status and a vet that does not start are the admin's, said by W0011 for
// the project user to pass on, doorCouldNotTell: the project has nothing to change. Its stdout
// holds only whole lines of its own forms, at most one problems line, within what the door
// reads: anything else is a broken vet, the admin's, never run again even when it asked to be.
// Its words on stderr are said with its verdict, above the door's line, an allow's too. A start
// handed over exits 1 for every refusal, as any command does.
func TestDoorVetVerdicts(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	refusal := "devopsy: error: refused by this server's check of the project's vetted.* labels"
	failed := "devopsy: error: " + report.VetFailed.Msg() + "\ndevopsy: | " + report.VetFailed.ForAdmin() + "\n"
	forNow := "devopsy: error: refused for now by this server's check of the project's vetted.* labels"
	for name, c := range map[string]struct {
		script string // the vet's, after reading stdin; "" for none there
		code   int
		said   string // what the door says, whole
	}{
		"allows":                {"exit 0", 0, ""},
		"allows, a count":       {"echo 'problems 0'; exit 0", 0, ""},
		"the project's":         {"echo 'bad label' >&2; exit 1", doorAskRefused, "bad label\n" + refusal + ", for what it says above, so nothing would start\n"},
		"the project's, counts": {"echo 'problems 2'; exit 1", doorAskRefused, refusal + ": 2 problems, above, so nothing would start\n"},
		"the project's, one":    {"echo 'problems 1'; exit 1", doorAskRefused, refusal + ": 1 problem, above, so nothing would start\n"},
		"for now":               {"echo 'blog still starts' >&2; exit 3", doorForNow, "blog still starts\n" + forNow + ", so nothing would start: try again\n"},
		"the admin's":           {"echo 'no jq' >&2; exit 2", doorCouldNotTell, "no jq\n" + failed},
		"allows, its words":     {"echo 'checked' >&2; exit 0", 0, "checked\n"},
		"another status":        {"exit 4", doorCouldNotTell, failed},
		"killed by a signal":    {"kill -9 $$", doorCouldNotTell, failed},
		"not there":             {"", doorCouldNotTell, failed},
		"another line":          {"echo hello; exit 0", doorCouldNotTell, failed},
		"again, another line":   {"echo again; echo hello; exit 0", doorCouldNotTell, failed},
		"a part of a line":      {"printf 'problems 2'; exit 1", doorCouldNotTell, failed},
		"two counts":            {"echo 'problems 1'; echo 'problems 1'; exit 1", doorCouldNotTell, failed},
		"a count of no form":    {"echo 'problems 02'; exit 1", doorCouldNotTell, failed},
		"an empty line":         {"echo; exit 0", doorCouldNotTell, failed},
		// A counter holds 18 digits (parseDecimal): a bump to past it would leave one no read
		// takes back.
		"a bump to the last number": {"echo 'bump shop 999999999999999998'; exit 0", 0, ""},
		"a bump past the last":      {"echo 'bump shop 999999999999999999'; exit 0", doorCouldNotTell, failed},
		// A megabyte, past what is read and past a full pipe's size after it, so a door that
		// stopped reading at its limit would leave the vet blocked on its write until its bound.
		"past what is read": {"head -c 1048576 /dev/zero | tr '\\0' x; echo; exit 0", doorCouldNotTell, failed},
	} {
		vet := filepath.Join(dir, strings.ReplaceAll(name, " ", "-"))
		if c.script != "" {
			write(t, vet, "#!/bin/sh\ncat >/dev/null\n"+c.script+"\n", 0o755)
		}
		var said bytes.Buffer
		side := vetSide(t, &said)
		side.judging, side.byKind = true, true
		if code := side.vet(remote.DoorVet{Label: "vetted.*", Command: vet}, []byte(`{"name":"shop-prod"}`)); code != c.code || said.String() != c.said {
			t.Errorf("%s: exit %d, said:\n%s\nwant exit %d, said:\n%s", name, code, said.String(), c.code, c.said)
		}
	}
	for _, c := range []struct {
		script string
		said   string
	}{
		{"echo 'problems 2'; exit 1", refusal + ": 2 problems, above, so nothing started\n"},
		{"exit 3", forNow + ", so nothing started: try again\n"},
		{"exit 2", failed},
	} {
		vet := filepath.Join(dir, "started")
		write(t, vet, "#!/bin/sh\ncat >/dev/null\n"+c.script+"\n", 0o755)
		var said bytes.Buffer
		side := vetSide(t, &said)
		side.handedOver = true
		if code := side.vet(remote.DoorVet{Label: "vetted.*", Command: vet}, nil); code != 1 || said.String() != c.said {
			t.Errorf("at a start, %s: exit %d, said:\n%s", c.script, code, said.String())
		}
	}
}

// A vet's bump lines are honoured after each of its runs, whatever its exit: each live
// project's counter made greater than the line's number, never lowered, so the same line twice
// is one bump, and a line for a project no live user's skipped, its directory never made. A run
// that printed again runs once more, after its bumps, under its own bound, and the rerun's
// verdict stands, an again in it running nothing more, and the rerun alone is told it is one
// (DEVOPSY_DOOR_RERUN=1, unset in the first run); a vet that did not print again runs once,
// whatever it bumped and however it exited.
func TestDoorVetBumpsThenRerunsWhenAsked(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	doorDir := filepath.Join(dir, "door")
	write(t, door.LiveUsersOf(doorDir), "devopsy-shop shop 00000000000000aa\ndevopsy-blog blog 00000000000000bb\n", 0o600)
	counter := door.GenerationCounterOf(doorDir, "blog")
	// vet runs a vet whose first run runs first and every later one then, and gives the door's
	// exit, a line for each run with its DEVOPSY_DOOR_RERUN ("unset" when it had none) and what
	// the door said.
	vet := func(t *testing.T, first, then string) (int, string, string) {
		t.Helper()
		d := t.TempDir()
		runs, v := filepath.Join(d, "runs"), filepath.Join(d, "vet")
		write(t, v, "#!/bin/sh\ncat >/dev/null\necho \"${DEVOPSY_DOOR_RERUN-unset}\" >>"+runs+"\nif [ \"$(grep -c . "+runs+")\" = 1 ]; then\n"+first+"\nelse\n"+then+"\nfi\n", 0o755)
		var said bytes.Buffer
		side := vetSide(t, &said)
		side.gens = generations{doorDir: doorDir}
		code := side.vet(remote.DoorVet{Label: "vetted.*", Command: v}, nil)
		return code, readString(runs), said.String()
	}
	refusal := "devopsy: error: refused by this server's check of the project's vetted.* labels"
	seen := filepath.Join(dir, "seen")
	if code, runs, said := vet(t, "echo 'bump blog 3'; echo 'bump gone 5'; echo again; exit 1", "cat "+counter+" >"+seen+"; echo 'problems 1'; exit 1"); code != 2 || runs != "unset\n1\n" ||
		said != refusal+": 1 problem, above, so nothing started\n" || readString(counter) != "4\n" || readString(seen) != "4\n" {
		t.Errorf("a rerun asked after a bump: exit %d, runs %q, counter %q, %q at the rerun, said:\n%s", code, runs, readString(counter), readString(seen), said)
	}
	if fileExists(door.GenerationsOf(doorDir, "gone")) {
		t.Error("a bump made a directory for a project no live user's")
	}
	if code, runs, said := vet(t, "echo 'bump blog 1'; exit 1", "exit 0"); code != 2 || runs != "unset\n" || said != refusal+", for what it says above, so nothing started\n" || readString(counter) != "4\n" {
		t.Errorf("a refusal after a bump below the counter, no rerun asked: exit %d, runs %q, counter %q, said:\n%s", code, runs, readString(counter), said)
	}
	if code, runs, said := vet(t, "echo 'bump blog 4'; echo 'bump blog 4'; echo again; exit 1", "echo 'bump blog 4'; echo again; exit 0"); code != 0 || runs != "unset\n1\n" || said != "" || readString(counter) != "5\n" {
		t.Errorf("one bump asked twice a run, in two runs, the rerun asking again: exit %d, runs %q, counter %q, said:\n%s", code, runs, readString(counter), said)
	}
	if code, runs, _ := vet(t, "echo again; exit 0", "exit 1"); code != 2 || runs != "unset\n1\n" {
		t.Errorf("an allow asking a rerun: exit %d, runs %q", code, runs)
	}
}

// trappedVet is a vet's script that asks to be run again, makes a temporary file at tmp,
// removed by its EXIT trap, then starts a child that outlives it unless killed, its pid written
// to child once there.
func trappedVet(tmp, child string) string {
	return "#!/bin/sh\necho again\n: >" + tmp + "\ntrap 'rm -f " + tmp + "' EXIT\ntrap 'exit 143' TERM\nsleep 30 & echo $! >" + child + ".new\nmv " + child + ".new " + child + "\nwait\n"
}

// A vet runs bounded: past its bound, the door ends its process group, what it started
// included, SIGTERM first so its traps clean up, and refuses the start as the admin's, by
// W0012, the wait said, never running it again though it asked: the bound is the whole wait,
// and a judge could not tell (doorCouldNotTell). Its bound is its own (vetWait) or, at a judge,
// what is left of the bound the judge's waits share (doorSide.bound), when that is less: the
// door's side of an ask never outlasts its caller's doorAskWait, and a vet cut by it is a wait
// that ran out (doorWaitRanOut), of the moment, with no W0012.
func TestDoorVetEndsAtItsBound(t *testing.T) {
	t.Parallel()
	for _, shared := range []bool{false, true} {
		dir := t.TempDir()
		vet, child, tmp := filepath.Join(dir, "vet"), filepath.Join(dir, "child"), filepath.Join(dir, "tmp")
		write(t, vet, trappedVet(tmp, child), 0o755)
		var said bytes.Buffer
		side := vetSide(t, &said)
		side.judging, side.byKind = true, true
		// Long enough for the vet to start its child under the parallel tests' load.
		want := doorCouldNotTell
		if shared {
			side.bound, want = newSharedBound(2*time.Second), doorWaitRanOut
		} else {
			side.vetWait = 2 * time.Second
		}
		start := time.Now()
		if code := side.vet(remote.DoorVet{Label: "vetted.*", Command: vet}, nil); code != want || time.Since(start) > 10*time.Second {
			t.Errorf("shared %v, a vet past its bound: exit %d after %s, want %d", shared, code, time.Since(start), want)
		}
		says := "devopsy: waiting for this server's check of the project's vetted.* labels, up to 2 seconds\ndevopsy: error: " + report.VetTimedOut.Msg() + "\ndevopsy: | " + report.VetTimedOut.ForAdmin() + "\n"
		// Cut by what was left of the request's time, not by its own: no W0012, which says the
		// vet's two minutes.
		if shared {
			says = "devopsy: waiting for this server's check of the project's vetted.* labels, up to 2 seconds\ndevopsy: error: " + vetCutShort("vetted.*", true) + "\n"
		}
		if said.String() != says {
			t.Errorf("shared %v, said:\n%s\nwant:\n%s", shared, said.String(), says)
		}
		waitGone(t, child)
		if fileExists(tmp) {
			t.Errorf("shared %v: the vet's EXIT trap never ran", shared)
		}
	}
}

// A judge's door side shares one bound across its waits from the request's start (judgeBound,
// before its file is taken), passed to the live users' list and the generations (begin); any
// other request none: a compose request's start is a hand-over, as long as the operator's
// command.
func TestDoorJudgeSharesOneBound(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	users := doorUsers{dir: dir, read: func() (*remote.Door, error) { return &remote.Door{}, nil }, log: report.New(io.Discard, false, 0)}
	for _, c := range []struct {
		request string
		bound   bool
	}{{"judge", true}, {"compose", false}, {"uids", false}} {
		side := &doorSide{policy: door.Policy{Project: "shop"}, log: report.New(io.Discard, false, 0), bound: judgeBound([]string{c.request})}
		if code := side.begin(users, []string{c.request}); code != 0 {
			t.Fatalf("%s: begin exit %d", c.request, code)
		}
		if (side.bound != nil) != c.bound || side.gens.bound != side.bound {
			t.Errorf("%s: a shared bound %v, its generations' the same %v", c.request, side.bound != nil, side.gens.bound == side.bound)
		}
		if left := side.bound.within(0); c.bound && (left > waitBound || left < waitBound-time.Minute) {
			t.Errorf("%s: %s left of the shared bound", c.request, left)
		}
	}
}

// waitGone fails unless the process whose pid is in file ends soon.
func waitGone(t *testing.T, file string) {
	t.Helper()
	pid, _ := strconv.Atoi(strings.TrimSpace(readString(file)))
	if pid <= 0 {
		t.Fatalf("no pid in %s", file)
	}
	for deadline := time.Now().Add(10 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Errorf("the vet's child (%d) outlived it", pid)
			return
		}
	}
}

// A vet's run ends with the vet, within its bound: a process it left behind in a session of its
// own, outside the group the door ends, still holding the vet's stdout and stderr, keeps the
// door neither past the vet's exit nor past the bound, and the vet's own exit is its verdict.
func TestDoorVetEndsThoughAStrayHoldsItsOutput(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("no setsid here")
	}
	dir := t.TempDir()
	vet, stray := filepath.Join(dir, "vet"), filepath.Join(dir, "stray")
	write(t, vet, "#!/bin/sh\ncat >/dev/null\nsetsid sleep 30 &\necho $! >"+stray+".new\nmv "+stray+".new "+stray+"\nexit 0\n", 0o755)
	var said bytes.Buffer
	side := vetSide(t, &said)
	side.vetWait = 2 * time.Second
	code := make(chan int, 1)
	go func() { code <- side.vet(remote.DoorVet{Label: "vetted.*", Command: vet}, nil) }()
	end := func() {
		if pid, _ := strconv.Atoi(strings.TrimSpace(readString(stray))); pid > 0 {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
	select {
	case got := <-code:
		end()
		if got != 0 {
			t.Errorf("a vet that allowed, a stray of its own left behind: exit %d, said:\n%s", got, said.String())
		}
	case <-time.After(10 * time.Second):
		end()
		t.Errorf("the door still waits 10 seconds after its vet exited, past its bound of 2, for a stray holding the vet's output; exit %d once the stray was killed", <-code)
	}
}

// A door interrupted while its vet runs (a release cancelled) ends the vet's process group,
// SIGTERM first so its traps clean up, then SIGKILL for a vet that ignores it, and ends with the
// signal's exit, within the two seconds sudo gives it before killing it (its terminate_command),
// which would leave the vet's group running: a vet left running would go on writing on the
// project's behalf. In a helper process (vetCutHelper), since the door then exits.
func TestDoorVetCutBySignal(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, c := range []struct{ name, script string }{
		{"trapped", trappedVet(filepath.Join(dir, "tmp"), filepath.Join(dir, "trapped.child"))},
		{"stubborn", "#!/bin/sh\ntrap '' TERM\necho $$ >" + filepath.Join(dir, "stubborn.child") + ".new\nmv " + filepath.Join(dir, "stubborn.child") + ".new " + filepath.Join(dir, "stubborn.child") + "\n" + testfile.Waits + "waitEnd " + dir + "\n"},
	} {
		vet, child := filepath.Join(dir, c.name), filepath.Join(dir, c.name+".child")
		write(t, vet, c.script, 0o755)
		door := exec.Command(os.Args[0], "-test.run", "^$")
		door.Env = append(os.Environ(), "DEVOPSY_TEST_VET_CUT="+vet)
		if err := door.Start(); err != nil {
			t.Fatal(err)
		}
		for deadline := time.Now().Add(startWait); !fileExists(child); time.Sleep(20 * time.Millisecond) {
			if time.Now().After(deadline) {
				_ = door.Process.Kill()
				t.Fatalf("%s: the vet never started", c.name)
			}
		}
		if err := door.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		signalled := time.Now()
		var exit *exec.ExitError
		if err := door.Wait(); !errors.As(err, &exit) || exit.ExitCode() != 128+int(syscall.SIGTERM) {
			t.Errorf("%s: the door went on past the signal (%v)", c.name, err)
		}
		if took := time.Since(signalled); took >= 2*time.Second {
			t.Errorf("%s: the door ended %s after the signal, past sudo's two seconds", c.name, took)
		}
		waitGone(t, child)
	}
	if fileExists(filepath.Join(dir, "tmp")) {
		t.Error("the vet's EXIT trap never ran")
	}
}

// vetCutHelper runs the vet at vet as the door does, for TestDoorVetCutBySignal to signal.
func vetCutHelper(vet string) {
	side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", Space: filepath.Join(filepath.Dir(vet), "space")}}
	os.Exit(side.vet(remote.DoorVet{Label: "vetted.*", Command: vet}, nil))
}

// A judge is a start's checks with nothing started: it holds the start locks and the
// generation while its vet runs and lets them go as it returns, claims no image, seals no bind
// (the vet reads the real path) and runs no exec, and its vet runs in the very environment a
// start's does; with images it claims what an up would start and judges the images' own
// labels, a vetted one refused, running no vet. A start then reaches the vet on the same labels,
// its image pinned and its bind sealed. A judge's exit says the kind of what refused it, decided
// where its error was made, for the restart's words and the activity: a refusal doorAskRefused
// (a label, a container the door did not make, a user with no key left), one of the moment
// doorForNow (the user's keys changed during the request), a wait that ran out doorWaitRanOut (a
// claim's for the server's images, held past the judge's bound), and what kept it from telling
// doorCouldNotTell (a vet's failure, the admin's; Docker's list of what runs unread); a start's
// is 2 for any, as ever.
//
// Not parallel: it sets PATH (doorFakes) and doorLog.
func TestDoorJudgeStartsNothing(t *testing.T) {
	acl, _ := doorFakes(t)
	dir := t.TempDir()
	saved := doorLog
	t.Cleanup(func() { doorLog = saved })
	doorLog = filepath.Join(dir, "refused.log")
	tree := filepath.Join(dir, "tree")
	conf := filepath.Join(tree, "prod", "conf")
	write(t, conf, "x\n", 0o644)
	docker := doorImageFake(t, dir)
	fakeManifest(t, dir, plainManifest("busybox"), "busybox:1.37")
	write(t, filepath.Join(dir, "store"), "devopsy.internal/shop-prod/web|sha256:s1||devopsy.internal/shop-prod/web|{\"Vetted.Enable\":\"true\"}\n", 0o644)
	root, doorDir := filepath.Join(dir, "root"), filepath.Join(dir, "door")
	store := uids.StoreAt(root)
	prod := uids.Owner{Project: "shop", Env: "prod"}
	uid, _, err := store.LookupPair(prod)
	if err != nil {
		t.Fatal(err)
	}
	claims, err := projectClaims(store, "shop")
	if err != nil {
		t.Fatal(err)
	}
	startLock := filepath.Join(root, uids.DirName, "locks", prod.String())
	gen := door.GenerationLockOf(doorDir, "shop", 0)
	// The vet keeps what it was given and whether the locks were held (1) or free (0), and
	// refuses when told.
	seen := filepath.Join(dir, "seen")
	probe := `perl -e 'use Fcntl ":flock"; open(my $f, "<", $ARGV[0]) or exit 2; exit(flock($f, LOCK_EX|LOCK_NB) ? 0 : 1)'`
	vet := filepath.Join(dir, "vet")
	write(t, vet, "#!/bin/sh\ncat >"+seen+".in\nenv | grep -v '^_=' | sort >"+seen+".env\n"+probe+" "+startLock+"; s=$?\n"+probe+" "+gen+"; echo \"$s $?\" >"+seen+".locks\n[ ! -f "+dir+"/admin ] || exit 2\n[ ! -f "+dir+"/refuse ]\n", 0o755)
	side := func() *doorSide {
		return &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", Space: filepath.Join(dir, "space"), Tree: tree},
			claims: claims, uidRoot: root, vets: []remote.DoorVet{{Label: "vetted.*", Command: vet}}, real: docker, imagesRoot: dir,
			env: []string{"PATH=" + os.Getenv("PATH")}, gens: generations{doorDir: doorDir}}
	}
	file := func(image string) map[string]any {
		return map[string]any{"name": "shop-prod", "services": map[string]any{"web": map[string]any{
			"image": image, "user": fmt.Sprintf("%d:%d", uid, uid), "security_opt": []any{"no-new-privileges"},
			"labels":  map[string]any{"vetted.x": "1"},
			"volumes": []any{map[string]any{"type": "bind", "source": conf, "target": "/conf", "read_only": true}},
		}}}
	}
	type given struct {
		Services map[string]struct {
			Image      string
			PullPolicy string `json:"pull_policy"`
			Labels     map[string]string
			Volumes    []struct{ Source string }
		}
	}
	read := func() given {
		t.Helper()
		var g given
		if err := json.Unmarshal([]byte(readString(seen+".in")), &g); err != nil {
			t.Fatalf("the vet's stdin: %v", err)
		}
		return g
	}
	code := side().answer([]string{"judge", "", "file", "", filepath.Join(tree, "prod")}, file("busybox:1.37"), nil)
	web := read().Services["web"]
	if code != 0 || web.Image != "busybox:1.37" || web.PullPolicy != "never" || len(web.Volumes) != 1 || web.Volumes[0].Source != conf || web.Labels["vetted.x"] != "1" {
		t.Errorf("the judge: exit %d, the vet read %+v", code, web)
	}
	if got := readString(seen + ".locks"); got != "1 1\n" {
		t.Errorf("the start lock and the generation while the vet ran (1 held): %q", got)
	}
	if !probeFree(t, startLock) || !probeFree(t, gen) {
		t.Error("the judge kept its locks after it returned")
	}
	if c := readString(filepath.Join(dir, "calls")); strings.Contains(c, "imagetools") || strings.Contains(c, "\nload") {
		t.Errorf("the judge claimed an image:\n%s", c)
	}
	if fileExists(side().policy.Sealed()) {
		t.Error("the judge sealed a bind")
	}
	judged := readString(seen + ".env")
	if code := side().answer([]string{"judge", "", "file", "", filepath.Join(tree, "prod"), "vets"}, file("busybox:1.37"), nil); code != 2 {
		t.Errorf("a judge of another word: exit %d", code)
	}

	// A label no vet's matches and none let through refuses before any vet runs, with the
	// admin's code.
	os.Remove(seen + ".in")
	var said bytes.Buffer
	unvetted := file("busybox:1.37")
	unvetted["services"].(map[string]any)["web"].(map[string]any)["labels"].(map[string]any)["other.x"] = "1"
	j := side()
	j.log = report.New(&said, false, 0)
	if code := j.answer([]string{"judge", "", "file", "", filepath.Join(tree, "prod")}, unvetted, nil); code != doorAskRefused || fileExists(seen+".in") ||
		!strings.Contains(said.String(), "web: the label other.x is one this server neither checks nor lets through\ndevopsy: error: W0013: ") {
		t.Errorf("a judge of an unchecked label: exit %d, a vet ran %v, said:\n%s", code, fileExists(seen+".in"), said.String())
	}

	// images: the claim an up makes, no vet.
	os.Remove(seen + ".in")
	if code := side().answer([]string{"judge", "", "file", "", filepath.Join(tree, "prod"), "images"}, file("busybox:1.37"), nil); code != 0 || fileExists(seen+".in") || !strings.Contains(readString(filepath.Join(dir, "calls")), "imagetools create ") {
		t.Errorf("the judge of images: exit %d, a vet ran %v, calls:\n%s", code, fileExists(seen+".in"), readString(filepath.Join(dir, "calls")))
	}
	if code := side().answer([]string{"judge", "", "file", "", filepath.Join(tree, "prod"), "images"}, file("devopsy.internal/shop-prod/web"), nil); code != doorAskRefused {
		t.Errorf("the judge of an image with a vet's label: exit %d", code)
	}
	// Docker not answering the read of the project's own image kept the judge from telling, as
	// a read of what runs that fails does: the image is there, and no build or pull passes it,
	// where one Docker says it has not is the project's to build or pull (inspectImage).
	write(t, filepath.Join(dir, "inspectdown"), "", 0o644)
	said.Reset()
	j = side()
	j.log = report.New(&said, false, 0)
	if code := j.answer([]string{"judge", "", "file", "", filepath.Join(tree, "prod"), "images"}, file("devopsy.internal/shop-prod/web"), nil); code != doorCouldNotTell {
		t.Errorf("the judge of images whose read of its own image Docker did not answer: exit %d, want %d, said:\n%s", code, doorCouldNotTell, said.String())
	}
	os.Remove(filepath.Join(dir, "inspectdown"))
	// A read as the project user that the judge's time ended is a wait that ran out, never a
	// refusal of what it read: resolving its directory, reading its logins for a claim, its
	// rendered file.
	bin := filepath.Dir(acl)
	for op, args := range map[string][]string{"real": {"judge", "", "file", "", filepath.Join(tree, "prod")}, "cat": {"judge", "", "file", "", filepath.Join(tree, "prod"), "images"}} {
		write(t, filepath.Join(bin, "slow-"+op), "", 0o644)
		j := side()
		j.bound = newSharedBound(time.Second)
		code := j.answer(args, file("busybox:1.37"), nil)
		os.Remove(filepath.Join(bin, "slow-"+op))
		if code != doorWaitRanOut {
			t.Errorf("a judge whose time ended its %s read: exit %d, want %d", op, code, doorWaitRanOut)
		}
	}
	write(t, filepath.Join(bin, "slow-take"), "", 0o644)
	_, err = takeFile("devopsy-shop", filepath.Join(dir, "rendered"), newSharedBound(time.Second))
	os.Remove(filepath.Join(bin, "slow-take"))
	j = side()
	j.judging, j.byKind = true, true
	if code := j.answer([]string{"judge", "", "file", "", filepath.Join(tree, "prod")}, nil, err); code != doorWaitRanOut {
		t.Errorf("a judge whose time ended the read of its rendered file (%v): exit %d, want %d", err, code, doorWaitRanOut)
	}
	// A rendered file that did not read, or read as no JSON (this fake's take answers nothing),
	// kept the judge from telling, a failure to read, never in a refusal's words.
	write(t, filepath.Join(bin, "fail-take"), "", 0o644)
	for _, hook := range []string{"fail-take", ""} {
		_, err = takeFile("devopsy-shop", filepath.Join(dir, "rendered"), newSharedBound(time.Second))
		os.Remove(filepath.Join(bin, "fail-take"))
		j = side()
		j.judging, j.byKind = true, true
		if code := j.answer([]string{"judge", "", "file", "", filepath.Join(tree, "prod")}, nil, err); code != doorCouldNotTell || err == nil || strings.HasPrefix(err.Error(), "refused") {
			t.Errorf("a judge whose rendered file did not read (%s: %v): exit %d, want %d", hook, err, code, doorCouldNotTell)
		}
	}
	// Its claim waiting for the server's images, which a removal holds past the judge's bound.
	held, err := os.OpenFile(filepath.Join(dir, remote.ImagesLock), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(held.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	said.Reset()
	j = side()
	j.log, j.bound = report.New(&said, false, 0), newSharedBound(2*time.Second)
	if code := j.answer([]string{"judge", "", "file", "", filepath.Join(tree, "prod"), "images"}, file("busybox:1.37"), nil); code != doorWaitRanOut {
		t.Errorf("the judge of images whose claim waits for the server's images past its bound: exit %d, want %d, said:\n%s", code, doorWaitRanOut, said.String())
	}
	held.Close()

	// What runs read through Docker: a read that fails could not tell, a container of the
	// project's names the door did not make refuses.
	write(t, filepath.Join(dir, "psfails"), "", 0o644)
	if code := side().answer([]string{"judge", "", "file", "", filepath.Join(tree, "prod")}, file("busybox:1.37"), nil); code != doorCouldNotTell {
		t.Errorf("a judge whose read of what runs failed: exit %d, want %d", code, doorCouldNotTell)
	}
	os.Remove(filepath.Join(dir, "psfails"))
	write(t, filepath.Join(dir, "psrows"), `["c1","shop-prod","","","shop-prod-web-1"]`+"\n", 0o644)
	if code := side().answer([]string{"judge", "", "file", "", filepath.Join(tree, "prod")}, file("busybox:1.37"), nil); code != doorAskRefused {
		t.Errorf("a judge beside a container the door did not make: exit %d, want %d", code, doorAskRefused)
	}
	os.Remove(filepath.Join(dir, "psrows"))

	// The user as the request found it, asked again before its vet runs: its keys changed since
	// is of the moment, no key left a refusal.
	keys := filepath.Join(dir, "keys")
	const key = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIEuaxIKUCdcH/5b0njntAmDSby4e2SdCbfB+x/kDNl8g op@laptop"
	write(t, keys, key+"\n", 0o600)
	at, err := os.Stat(keys)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		keys string
		want int
	}{{key + "\n" + key + "\n", doorForNow}, {"# none\n", doorAskRefused}} {
		write(t, keys, c.keys, 0o600)
		j := side()
		j.keysFile, j.keysAt = keys, at
		if code := j.answer([]string{"judge", "", "file", "", filepath.Join(tree, "prod")}, file("busybox:1.37"), nil); code != c.want {
			t.Errorf("a judge whose user's keys are now %q: exit %d, want %d", c.keys, code, c.want)
		}
	}

	// The start, refused by its vet so that the door does not exec: the same environment.
	write(t, filepath.Join(dir, "refuse"), "", 0o644)
	if code := side().compose("", file("busybox:1.37"), "", filepath.Join(tree, "prod"), []string{"up", "-d"}); code != 2 {
		t.Fatalf("the start: exit %d", code)
	}
	if got := readString(seen + ".env"); got != judged {
		t.Errorf("a start's vet ran in\n%s\na judge's in\n%s", got, judged)
	}
	if web := read().Services["web"]; web.Image == "busybox:1.37" || web.Volumes[0].Source == conf || web.Labels["vetted.x"] != "1" {
		t.Errorf("the start's vet read %+v", web)
	}
	// A vet's failure, the admin's, is what kept a judge from telling, and a refusal like any
	// other at a start.
	write(t, filepath.Join(dir, "admin"), "", 0o644)
	if code := side().answer([]string{"judge", "", "file", "", filepath.Join(tree, "prod")}, file("busybox:1.37"), nil); code != doorCouldNotTell {
		t.Errorf("a judge whose vet failed: exit %d, want %d", code, doorCouldNotTell)
	}
	if code := side().compose("", file("busybox:1.37"), "", filepath.Join(tree, "prod"), []string{"up", "-d"}); code != 2 {
		t.Errorf("a start whose vet failed: exit %d", code)
	}
	// Handed over, as a project user's compose is, its exit the command's: 1 for any refusal,
	// one of the moment included.
	handed := side()
	handed.handedOver = true
	if code := handed.compose("", file("busybox:1.37"), "", filepath.Join(tree, "prod"), []string{"up", "-d"}); code != 1 {
		t.Errorf("a start handed over whose vet failed: exit %d, want 1", code)
	}
}

// A request whose start fails on the live users' list says nothing of where the deploy user
// keeps it: the door's settings that do not read by their code (W0014), any other failure in
// words with no path, the path in the refusals' log alone. Either kept a judge from telling
// (doorCouldNotTell); a start refuses as for any refusal.
func TestDoorBeginSaysNoPath(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, c := range []struct {
		err  error
		want string
	}{
		{&remote.DoorUnread{Err: errors.New(dir + "/users/devopsy-shop.yaml: unknown key")}, report.DoorConfigUnread.Msg()},
		{errors.New("open " + dir + "/live-users.tmp: permission denied"), report.DoorRecordsUnwritten.Msg()},
	} {
		for request, exit := range map[string]int{"compose": 2, "judge": doorCouldNotTell} {
			var said bytes.Buffer
			users := doorUsers{dir: dir, read: func() (*remote.Door, error) { return nil, c.err }, log: report.New(io.Discard, false, 0)}
			side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop"}, log: report.New(&said, false, 0)}
			if code := side.begin(users, []string{request}); code != exit || !strings.Contains(said.String(), c.want) || strings.Contains(said.String(), dir) {
				t.Errorf("%s, %v: exit %d, want %d, said:\n%s", request, c.err, code, exit, said.String())
			}
		}
	}
}

// A request whose start gives up waiting for the lock of the live users' list says the wait's
// own words, for now, and nothing of where the deploy user keeps the list (startFailed), its
// whole error in the refusals' log alone, as the start's other failures (TestDoorBeginSaysNoPath):
// a judge exits doorWaitRanOut for it, a start as for any refusal.
func TestDoorStartWaitSaysNoPath(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	quiet := report.New(io.Discard, false, 0)
	// Another request's rewrite holds the list's lock past this one's wait.
	held, err := takeLock(context.Background(), door.LiveUsersOf(dir)+".lock", syscall.LOCK_EX, boundedWait{what: "the test's hold"}, quiet)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	for _, request := range []string{"compose", "judge"} {
		var said bytes.Buffer
		users := doorUsers{dir: dir, read: func() (*remote.Door, error) { return &remote.Door{}, nil }, log: quiet, wait: 50 * time.Millisecond}
		side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop"}, log: report.New(&said, false, 0)}
		code := side.begin(users, []string{request})
		if code == 0 || !strings.Contains(said.String(), "did not end in") || !strings.Contains(said.String(), "refused for now: ") || (request == "judge") != (code == doorWaitRanOut) {
			t.Fatalf("%s: a start whose wait for the list's lock ran out: exit %d, said:\n%s", request, code, said.String())
		}
		if strings.Contains(said.String(), dir) {
			t.Errorf("%s: the refusal names where the deploy user keeps the list (%s):\n%s", request, dir, said.String())
		}
	}
}

// A vet's refusal is recorded (its door-refused line, its line in the refusals' log) whatever
// its caller does with the door's stderr: the vet's words are held and said with its verdict,
// after the record, never passed on as they come, so a caller that closed its reading end (the
// door ending at its first word) or leaves it full and unread (the door stopped at that write)
// still leaves the refusal recorded. The control: with its stderr read, the vet's words come
// first, above the door's line.
func TestADoorVetsRefusalIsRecordedWhateverItsStderr(t *testing.T) {
	t.Parallel()
	t.Run("closed, or read", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		doorImageFake(t, dir)
		write(t, filepath.Join(dir, "sudo"), "#!/bin/sh\nshift 5\n[ \"$1\" = real ] || exit 1\nprintf '%s\\n' \"$2\"\n", 0o755)
		private := "registry.example.com/blog/private"
		fakeManifest(t, dir, plainManifest("private"), private+":1")
		vet := filepath.Join(dir, "vet")
		write(t, vet, "#!/bin/sh\ncat >/dev/null\necho 'vetted.x: not on this server' >&2\nexit 1\n", 0o755)
		file := `{"name":"shop-prod","services":{"web":{"image":"` + private + `:1","user":"10001:10001","security_opt":["no-new-privileges"],"labels":{"vetted.x":"1"}}}}`
		log, kept := filepath.Join(dir, "activity.log"), filepath.Join(dir, "refused.log")
		run := func(closed bool) (string, string, []activity.Line) {
			write(t, log, "", 0o600)
			write(t, kept, "", 0o600)
			c := exec.Command(os.Args[0], "-test.run", "^$")
			c.Env = append(os.Environ(), "DEVOPSY_TEST_DOOR_COMPOSE="+dir, "DEVOPSY_TEST_DOOR_ACTIVITY="+log, "DEVOPSY_TEST_DOOR_LOG="+kept,
				"PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"), "DEVOPSY_TEST_DOOR_VERB=up -d", "DEVOPSY_TEST_DOOR_ASKED=up",
				"DEVOPSY_TEST_DOOR_FILE="+file, "DEVOPSY_TEST_DOOR_VET="+vet, "DEVOPSY_TEST_DOOR_GENERATIONS="+filepath.Join(dir, "door"))
			var said bytes.Buffer
			if closed {
				r, w, err := os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				r.Close()
				defer w.Close()
				c.Stderr = w
			} else {
				c.Stderr = &said
			}
			_ = c.Run()
			return c.ProcessState.String(), said.String(), activityLinesAt(t, log)
		}
		refused := func(ls []activity.Line) bool {
			return slices.ContainsFunc(ls, func(l activity.Line) bool {
				return l.Kind == activity.KindDoorRefused && l.What == activity.DoorRefusedVet
			})
		}
		if state, said, ls := run(false); !refused(ls) || readString(kept) == "" || !strings.HasPrefix(said, "vetted.x: not on this server") {
			t.Fatalf("the control (%s): lines %+v, refusals' log %q, said:\n%s", state, ls, readString(kept), said)
		}
		if state, _, ls := run(true); !refused(ls) || readString(kept) == "" {
			t.Errorf("a vet's refusal with the door's stderr closed (the door: %s): lines %+v, refusals' log %q", state, ls, readString(kept))
		}
	})
	t.Run("full and unread", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		doorImageFake(t, dir)
		write(t, filepath.Join(dir, "sudo"), "#!/bin/sh\nshift 5\n[ \"$1\" = real ] || exit 1\nprintf '%s\\n' \"$2\"\n", 0o755)
		private := "registry.example.com/blog/private"
		fakeManifest(t, dir, plainManifest("private"), private+":1")
		// The vet says why, marks its end and refuses.
		vet := filepath.Join(dir, "vet")
		write(t, vet, "#!/bin/sh\ncat >/dev/null\necho 'vetted.x: not on this server' >&2\n: >\"$0.ended\"\nexit 1\n", 0o755)
		file := `{"name":"shop-prod","services":{"web":{"image":"` + private + `:1","user":"10001:10001","security_opt":["no-new-privileges"],"labels":{"vetted.x":"1"}}}}`
		log, kept := filepath.Join(dir, "activity.log"), filepath.Join(dir, "refused.log")
		write(t, log, "", 0o600)
		write(t, kept, "", 0o600)
		// The door's stderr, a pipe its caller never reads, full.
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		defer w.Close()
		// One look at the descriptor: each Fd sets it to block again.
		fd := int(w.Fd())
		if err := syscall.SetNonblock(fd, true); err != nil {
			t.Fatal(err)
		}
		for buf := make([]byte, 4096); ; {
			if _, err := syscall.Write(fd, buf); err != nil {
				break
			}
		}
		if err := syscall.SetNonblock(fd, false); err != nil {
			t.Fatal(err)
		}
		c := exec.Command(os.Args[0], "-test.run", "^$")
		c.Env = append(os.Environ(), "DEVOPSY_TEST_DOOR_COMPOSE="+dir, "DEVOPSY_TEST_DOOR_ACTIVITY="+log, "DEVOPSY_TEST_DOOR_LOG="+kept,
			"PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"), "DEVOPSY_TEST_DOOR_VERB=up -d", "DEVOPSY_TEST_DOOR_ASKED=up",
			"DEVOPSY_TEST_DOOR_FILE="+file, "DEVOPSY_TEST_DOOR_VET="+vet, "DEVOPSY_TEST_DOOR_GENERATIONS="+filepath.Join(dir, "door"))
		c.Stderr = w
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() {
			_ = c.Wait()
			close(done)
		}()
		ended := false
		defer func() {
			if !ended {
				_ = c.Process.Kill()
				<-done
			}
		}()
		// until waits for cond within bound, and says whether it came; the door's end ends the wait.
		until := func(bound time.Duration, cond func() bool) bool {
			for end := time.Now().Add(bound); !cond(); {
				if ended || time.Now().After(end) {
					return cond()
				}
				select {
				case <-done:
					ended = true
				case <-time.After(10 * time.Millisecond):
				}
			}
			return true
		}
		// The vet ended, its words said and its exit the door's to read.
		if !until(startWait, func() bool { _, err := os.Stat(vet + ".ended"); return err == nil }) {
			t.Fatalf("the vet never ended (the door ended: %v), the refusals' log %q", ended, readString(kept))
		}
		recorded := func() bool {
			return readString(kept) != "" && slices.ContainsFunc(activityLinesAt(t, log), func(l activity.Line) bool {
				return l.Kind == activity.KindDoorRefused && l.What == activity.DoorRefusedVet
			})
		}
		// The vet's verdict is the door's to record once the vet ended: ten seconds are far past
		// the second its Wait gives a vet's pipes (WaitDelay).
		if !until(10*time.Second, recorded) {
			t.Errorf("a vet's refusal with the door's stderr full and unread left no record (the door ended: %v): the refusals' log %q, the activity log:\n%s", ended, readString(kept), readString(log))
		}
	})
}

// A vet that runs past the door's quiet time for it (vetQuiet) has its wait said as it goes on,
// before its words and its verdict, and its refusal is recorded (its door-refused line, the
// refusals' log) whatever its caller does with the door's stderr: the door's output is queued
// (queuedOut), a write to a closed pipe an error it goes past. In a helper process, as the door
// is.
func TestASlowVetsRefusalIsRecordedWithItsStderrClosed(t *testing.T) {
	t.Parallel()
	run := func(t *testing.T, closed bool) (string, string, string, []activity.Line) {
		dir := t.TempDir()
		doorImageFake(t, dir)
		write(t, filepath.Join(dir, "sudo"), "#!/bin/sh\nshift 5\n[ \"$1\" = real ] || exit 1\nprintf '%s\\n' \"$2\"\n", 0o755)
		private := "registry.example.com/blog/private"
		fakeManifest(t, dir, plainManifest("private"), private+":1")
		vet := filepath.Join(dir, "vet")
		// Past the door's quiet time for it, then a refusal of the project's.
		write(t, vet, "#!/bin/sh\ncat >/dev/null\nsleep 2.5\necho 'vetted.x: not on this server' >&2\nexit 1\n", 0o755)
		file := `{"name":"shop-prod","services":{"web":{"image":"` + private + `:1","user":"10001:10001","security_opt":["no-new-privileges"],"labels":{"vetted.x":"1"}}}}`
		log, kept := filepath.Join(dir, "activity.log"), filepath.Join(dir, "refused.log")
		write(t, log, "", 0o600)
		write(t, kept, "", 0o600)
		c := exec.Command(os.Args[0], "-test.run", "^$")
		c.Env = append(os.Environ(), "DEVOPSY_TEST_DOOR_COMPOSE="+dir, "DEVOPSY_TEST_DOOR_ACTIVITY="+log, "DEVOPSY_TEST_DOOR_LOG="+kept,
			"PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"), "DEVOPSY_TEST_DOOR_VERB=up -d", "DEVOPSY_TEST_DOOR_ASKED=up",
			"DEVOPSY_TEST_DOOR_FILE="+file, "DEVOPSY_TEST_DOOR_VET="+vet, "DEVOPSY_TEST_DOOR_GENERATIONS="+filepath.Join(dir, "door"))
		var said bytes.Buffer
		if closed {
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			r.Close()
			defer w.Close()
			c.Stderr = w
		} else {
			c.Stderr = &said
		}
		_ = c.Run()
		return c.ProcessState.String(), said.String(), readString(kept), activityLinesAt(t, log)
	}
	refused := func(ls []activity.Line) bool {
		return slices.ContainsFunc(ls, func(l activity.Line) bool {
			return l.Kind == activity.KindDoorRefused && l.What == activity.DoorRefusedVet
		})
	}
	t.Run("read", func(t *testing.T) {
		t.Parallel()
		state, said, kept, ls := run(t, false)
		wait, words := strings.Index(said, "waiting for this server's check"), strings.Index(said, "vetted.x: not on this server")
		if !refused(ls) || kept == "" || wait < 0 || words < wait {
			t.Fatalf("the control (%s): lines %+v, refusals' log %q, said:\n%s", state, ls, kept, said)
		}
	})
	t.Run("closed", func(t *testing.T) {
		t.Parallel()
		if state, _, kept, ls := run(t, true); !refused(ls) || kept == "" {
			var kinds []string
			for _, l := range ls {
				kinds = append(kinds, l.Kind)
			}
			t.Errorf("a slow vet's refusal with the door's stderr closed (the door: %s): the activity log's lines %v, the refusals' log %q", state, kinds, kept)
		}
	})
}

// A vet past its bound (vetWait) is ended at it, its group with it, though the caller leaves the
// door's stderr full and unread: the wait's line said at the bound is queued (queuedOut), never
// written by the door itself, and the door goes on.
func TestAVetPastItsBoundEndsWithTheDoorsStderrUnread(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	vet, child, tmp := filepath.Join(dir, "vet"), filepath.Join(dir, "child"), filepath.Join(dir, "tmp")
	write(t, vet, trappedVet(tmp, child), 0o755)
	// The door's stderr, a pipe its caller never reads, full.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	fd := int(w.Fd())
	if err := syscall.SetNonblock(fd, true); err != nil {
		t.Fatal(err)
	}
	for buf := make([]byte, 4096); ; {
		if _, err := syscall.Write(fd, buf); err != nil {
			break
		}
	}
	if err := syscall.SetNonblock(fd, false); err != nil {
		t.Fatal(err)
	}
	// The door's output as runDoor makes it: queued, never stopping the door (queuedOut).
	side := &doorSide{policy: vetSide(t, &bytes.Buffer{}).policy, log: report.New(newQueuedOut(w, doorOutCap, nil), false, 0), vetWait: time.Second}
	code := make(chan int, 1)
	go func() { code <- side.vet(remote.DoorVet{Label: "vetted.*", Command: vet}, nil) }()
	var pid int
	for deadline := time.Now().Add(startWait); pid <= 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the vet's child never started")
		}
		pid, _ = strconv.Atoi(strings.TrimSpace(readString(child)))
	}
	// Its bound a second, its group ended within a few past it.
	ended := false
	for deadline := time.Now().Add(5 * time.Second); !ended && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		ended = syscall.Kill(pid, 0) != nil
	}
	if !ended {
		t.Errorf("the vet's child outlived its bound of a second by 5 seconds, the door's stderr unread")
	}
	// The pipe read at last: the door goes on, and the vet's group ends.
	go func() { _, _ = io.Copy(io.Discard, r) }()
	select {
	case <-code:
	case <-time.After(startWait):
		t.Error("the door never ended once its stderr was read")
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
}

// A vet's first run that asked to be run again has its words said where its user, asked for again
// before the rerun (stillAsked), is refused: the vet ran and said them (sayVetWords).
func TestAFirstRunsWordsAreSaidWhenItsRerunIsRefused(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	keys := filepath.Join(dir, "keys")
	const key = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIEuaxIKUCdcH/5b0njntAmDSby4e2SdCbfB+x/kDNl8g op@laptop"
	write(t, keys, key+"\n", 0o600)
	at, err := os.Stat(keys)
	if err != nil {
		t.Fatal(err)
	}
	// The first run says why it asks again; a key is added meanwhile, which renews the keys file.
	vet := filepath.Join(dir, "vet")
	write(t, vet, "#!/bin/sh\ncat >/dev/null\necho 'vetted.x: the registry is still copying' >&2\nprintf '%s\\n' '"+key+"' >>"+keys+"\necho again\nexit 0\n", 0o755)
	var said bytes.Buffer
	side := vetSide(t, &said)
	side.keysFile, side.keysAt = keys, at
	if code := side.vet(remote.DoorVet{Label: "vetted.*", Command: vet}, nil); code == 0 {
		t.Fatalf("the rerun was not refused: said:\n%s", said.String())
	}
	if !strings.Contains(said.String(), "vetted.x: the registry is still copying") {
		t.Errorf("the vet's words of its first run, its rerun refused before it ran, never said:\n%s", said.String())
	}
}

// A vet's words with no last newline get one before the door's line (sayVetWords), which starts
// a line of its own and so reads as the door's; words past vetMaxOut, cut mid-line, are said cut
// by a line of the door's after them, and the refusal's record says so too.
func TestAVetsWordsWithNoNewlineLeaveTheDoorsLineItsOwn(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		what, words string
		cut         bool
	}{
		{"no last newline", "printf 'vetted.x: not on this server' >&2", false},
		{"past the cap", "head -c 70000 /dev/zero | tr '\\0' x >&2", true},
	} {
		dir := t.TempDir()
		vet := filepath.Join(dir, "vet")
		write(t, vet, "#!/bin/sh\ncat >/dev/null\n"+c.words+"\nexit 1\n", 0o755)
		var said bytes.Buffer
		side := vetSide(t, &said)
		if code := side.vet(remote.DoorVet{Label: "vetted.*", Command: vet}, nil); code == 0 {
			t.Fatalf("%s: the vet's refusal allowed: said:\n%s", c.what, said.String())
		}
		lines := strings.Split(strings.TrimSuffix(said.String(), "\n"), "\n")
		if !slices.ContainsFunc(lines, func(l string) bool { return strings.HasPrefix(l, "devopsy: error: refused by ") }) {
			t.Errorf("%s: the door's verdict starts no line of its own:\n%s", c.what, said.String())
		}
		if cutSaid := slices.Contains(lines, "devopsy: the vet's words past the first 64 KiB were left out"); cutSaid != c.cut {
			t.Errorf("%s: the cut said %v, want %v:\n%.300s", c.what, cutSaid, c.cut, said.String())
		}
	}
	if what, _ := withVetWords("refused", vetSaid{errors.New("refused"), vetWords{"x", true}}); !strings.HasSuffix(what, "the vet said, its words "+vetCutWords+": x") {
		t.Errorf("a refusal's record of words cut: %q", what)
	}
}

// A vet's words are said whatever ends its run at the door: where a bump it asked for fails (the
// other project's record held past the wait, a refusal for now, startFailed), what the vet said
// is above the door's refusal, as it is above a verdict.
func TestAVetsWordsAreSaidWhenItsBumpFails(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	doorDir := filepath.Join(dir, "door")
	write(t, door.LiveUsersOf(doorDir), "devopsy-blog blog 00000000000000bb\n", 0o600)
	// Another request holds the record of blog's starts past this one's wait.
	held, err := generations{doorDir: doorDir}.mutex("blog")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	const words = "vetted.x: taken by blog, whose starts end first"
	v := filepath.Join(dir, "vet")
	write(t, v, "#!/bin/sh\ncat >/dev/null\necho '"+words+"' >&2\necho 'bump blog 0'\nexit 3\n", 0o755)
	var said bytes.Buffer
	side := vetSide(t, &said)
	side.gens = generations{doorDir: doorDir, log: side.log, wait: 300 * time.Millisecond}
	code := side.vet(remote.DoorVet{Label: "vetted.*", Command: v}, nil)
	// The control: the bump's wait ran out, and the door refused for it.
	if code == 0 || !strings.Contains(said.String(), "refused for now: the record of blog's starts still held by another request") {
		t.Fatalf("the bump's wait did not refuse the start: exit %d, said:\n%s", code, said.String())
	}
	if !strings.Contains(said.String(), words+"\n") {
		t.Errorf("the vet's words are said nowhere once its bump failed, said:\n%s", said.String())
	}
}

// A vet's refusal is recorded (its line of the refusals' log, its door-refused line) whatever
// the caller does with the door's stderr, and a bump's wait for a project's record another
// request holds is said as it comes: with the door's stderr closed the door ends with the refusal
// kept, and with it read the caller reads of the wait while the record is held. In a helper
// process, as the door is; the test holds the record until the door ended (closed), or until it
// has read the wait's line (read).
func TestAVetsRefusalIsRecordedWhateverItsCallersPipe(t *testing.T) {
	t.Parallel()
	for _, closed := range []bool{true, false} {
		name := "read"
		if closed {
			name = "closed"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			doorImageFake(t, dir)
			write(t, filepath.Join(dir, "sudo"), "#!/bin/sh\nshift 5\n[ \"$1\" = real ] || exit 1\nprintf '%s\\n' \"$2\"\n", 0o755)
			private := "registry.example.com/blog/private"
			fakeManifest(t, dir, plainManifest("private"), private+":1")
			doorDir := filepath.Join(dir, "door")
			write(t, door.LiveUsersOf(doorDir), "devopsy-blog blog 00000000000000bb\n", 0o600)
			// Another request holds the record of blog's starts.
			held, err := generations{doorDir: doorDir}.mutex("blog")
			if err != nil {
				t.Fatal(err)
			}
			let := func() {
				if held != nil {
					held.Close()
					held = nil
				}
			}
			defer let()
			vet := filepath.Join(dir, "vet")
			write(t, vet, "#!/bin/sh\ncat >/dev/null\necho 'vetted.x: taken by blog' >&2\necho 'bump blog 0'\n: >\"$0.ended\"\nexit 1\n", 0o755)
			file := `{"name":"shop-prod","services":{"web":{"image":"` + private + `:1","user":"10001:10001","security_opt":["no-new-privileges"],"labels":{"vetted.x":"1"}}}}`
			log, kept := filepath.Join(dir, "activity.log"), filepath.Join(dir, "refused.log")
			write(t, log, "", 0o600)
			write(t, kept, "", 0o600)
			c := exec.Command(os.Args[0], "-test.run", "^$")
			c.Env = append(os.Environ(), "DEVOPSY_TEST_DOOR_COMPOSE="+dir, "DEVOPSY_TEST_DOOR_ACTIVITY="+log, "DEVOPSY_TEST_DOOR_LOG="+kept,
				"PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"), "DEVOPSY_TEST_DOOR_VERB=up -d", "DEVOPSY_TEST_DOOR_ASKED=up",
				"DEVOPSY_TEST_DOOR_FILE="+file, "DEVOPSY_TEST_DOOR_VET="+vet, "DEVOPSY_TEST_DOOR_GENERATIONS="+doorDir)
			// The activity log's door-refused lines, and whether a refusal is kept in both records.
			refusedLines := func() []activity.Line {
				return slices.DeleteFunc(activityLinesAt(t, log), func(l activity.Line) bool { return l.Kind != activity.KindDoorRefused })
			}
			recorded := func() bool { return readString(kept) != "" && len(refusedLines()) > 0 }
			if closed {
				// A pipe with no reader, the door its one writer.
				r, w, err := os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				r.Close()
				c.Stderr = w
				err = c.Start()
				w.Close()
				if err != nil {
					t.Fatal(err)
				}
				done := make(chan struct{})
				go func() {
					_ = c.Wait()
					close(done)
				}()
				select {
				case <-done:
				case <-time.After(startWait):
					_ = c.Process.Kill()
					<-done
					t.Fatal("the door did not end, its stderr closed and blog's record held")
				}
				let()
				// The control: the vet ran to its refusal.
				if _, err := os.Stat(vet + ".ended"); err != nil {
					t.Fatalf("the vet never ended (the door: %s): %v", c.ProcessState, err)
				}
				if !recorded() {
					t.Errorf("the vet refused, and the door ended on a closed stderr (the door: %s) with the refusal not recorded: the refusals' log %q, the activity log's door-refused lines %d",
						c.ProcessState, readString(kept), len(refusedLines()))
				}
				return
			}
			stderr, err := c.StderrPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := c.Start(); err != nil {
				t.Fatal(err)
			}
			lines := make(chan string)
			go func() {
				defer close(lines)
				for sc := bufio.NewScanner(stderr); sc.Scan(); {
					lines <- sc.Text()
				}
			}()
			ended := false
			defer func() {
				if !ended {
					_ = c.Process.Kill()
					for range lines {
					}
					_ = c.Wait()
				}
			}()
			// What the caller reads, up to the wait's line or the door's end.
			var said []string
			waited := false
			bound := time.After(startWait)
		read:
			for {
				select {
				case line, ok := <-lines:
					if !ok {
						break read
					}
					said = append(said, line)
					if strings.Contains(line, "waiting for the record of blog's starts") {
						waited = true
						break read
					}
				case <-bound:
					t.Fatalf("the door neither said its wait for blog's record nor ended, said:\n%s", strings.Join(said, "\n"))
				}
			}
			// The record let go, the door goes on to its end.
			let()
			for line := range lines {
				said = append(said, line)
			}
			_ = c.Wait()
			ended = true
			if !recorded() {
				t.Fatalf("the vet's refusal left no record at all (the door: %s), said:\n%s", c.ProcessState, strings.Join(said, "\n"))
			}
			if !waited {
				t.Errorf("the door never said its wait for blog's record, said:\n%s", strings.Join(said, "\n"))
			}
		})
	}
}
