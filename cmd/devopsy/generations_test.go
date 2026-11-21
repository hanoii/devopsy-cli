package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/pathlock"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// probeFree says whether a try exclusive on file, on a descriptor of its own, finds it free, as
// a vet probes a generation's lock file.
func probeFree(t *testing.T, file string) bool {
	t.Helper()
	l, err := pathlock.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	ok, err := l.Try(syscall.LOCK_EX)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

// A vet's bump lines raise each live project's counter past the line's number, never lower it,
// so the same line twice is one bump; a line for a project no live user's is skipped, its
// directory never made. A vet that refused for the project after a bump runs once more, under
// its own bound, and its verdict is the rerun's, said once; a bump in the rerun is done, and
// nothing runs a third time. A vet that allowed, or refused with no bump of a live project's,
// runs once. A last run that refused after a bump with no problems line said nothing for the
// project to fix, its rerun meant to: of the moment, the door saying to try again.
func TestDoorVetBumpsAndRerunsOnce(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	doorDir := filepath.Join(dir, "door")
	write(t, door.LiveUsersOf(doorDir), "devopsy-shop shop 00000000000000aa\ndevopsy-blog blog 00000000000000bb\n", 0o600)
	runs := filepath.Join(dir, "runs")
	counter := door.GenerationCounterOf(doorDir, "blog")
	vet := func(t *testing.T, out string, exit int) (int, int, string) {
		t.Helper()
		_ = os.Remove(runs)
		v := filepath.Join(t.TempDir(), "vet")
		write(t, v, "#!/bin/sh\ncat >/dev/null\necho run >>"+runs+"\nprintf '"+out+"'\nexit "+string(rune('0'+exit))+"\n", 0o755)
		var said bytes.Buffer
		side := vetSide(t, &said)
		side.gens = generations{doorDir: doorDir}
		code := side.vet(remote.DoorVet{Prefix: "vetted.", Command: v}, nil)
		return code, strings.Count(readString(runs), "run\n"), said.String()
	}
	refusal := "devopsy: error: refused by this server's check of the project's vetted.* labels: 1 problem, above, so nothing started\n"
	if code, n, said := vet(t, "bump blog 3\\nbump gone 5\\nproblems 1\\n", 1); code != 2 || n != 2 || said != refusal || readString(counter) != "4\n" {
		t.Errorf("a refusal after a bump: exit %d, %d runs, counter %q, said:\n%s", code, n, readString(counter), said)
	}
	if fileExists(door.GenerationsOf(doorDir, "gone")) {
		t.Error("a bump made a directory for a project no live user's")
	}
	if code, n, _ := vet(t, "bump blog 1\\n", 0); code != 0 || n != 1 || readString(counter) != "4\n" {
		t.Errorf("an allow after a bump below the counter: exit %d, %d runs, counter %q", code, n, readString(counter))
	}
	forNow := "devopsy: error: refused for now by this server's check of the project's vetted.* labels, so nothing started: try again\n"
	if code, n, said := vet(t, "bump blog 4\\nbump blog 4\\n", 1); code != doorForNow || n != 2 || said != forNow || readString(counter) != "5\n" {
		t.Errorf("one bump asked twice a run, in two runs: exit %d, %d runs, counter %q, said:\n%s", code, n, readString(counter), said)
	}
	if code, n, said := vet(t, "bump gone 1\\n", 1); code != doorForNow || n != 1 || said != forNow {
		t.Errorf("a refusal with a bump of no live project's alone: exit %d, %d runs, said:\n%s", code, n, said)
	}
	if code, n, _ := vet(t, "bump gone 1\\nproblems 1\\n", 1); code != 2 || n != 1 {
		t.Errorf("a refusal with a bump and its problems: exit %d, %d runs", code, n)
	}
	if code, n, _ := vet(t, "", 1); code != 2 || n != 1 {
		t.Errorf("a refusal with no bump: exit %d, %d runs", code, n)
	}
}

// A bump whose wait for its project's mutex runs out refuses the start, saying so, the counter
// left as it was: of the moment.
func TestDoorVetBumpWaitEnds(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	doorDir := filepath.Join(dir, "door")
	write(t, door.LiveUsersOf(doorDir), "devopsy-blog blog 00000000000000bb\n", 0o600)
	held, err := generations{doorDir: doorDir}.mutex("blog")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	v := filepath.Join(dir, "vet")
	write(t, v, "#!/bin/sh\ncat >/dev/null\necho 'bump blog 0'\n", 0o755)
	var said bytes.Buffer
	side := vetSide(t, &said)
	side.gens = generations{doorDir: doorDir, log: side.log, wait: 300 * time.Millisecond}
	if code := side.vet(remote.DoorVet{Prefix: "vetted.", Command: v}, nil); code != doorForNow ||
		!strings.Contains(said.String(), "devopsy: error: refused: the record of blog's starts still held by another request after 300ms: try again\n") ||
		fileExists(door.GenerationCounterOf(doorDir, "blog")) {
		t.Errorf("exit %d, counter %q, said:\n%s", code, readString(door.GenerationCounterOf(doorDir, "blog")), said.String())
	}
}

// A start takes its project's current generation, the counter's number, shared before its vets
// and keeps it to compose's end across the exec, as the start locks are: a probe from outside
// finds it held from the vet on and while compose runs, and free once compose ended; the vet is
// told where the generations are. In a helper process (doorComposeHelper), since the door execs
// compose, here the fake docker, which probes the lock file (FAKE_PROBE).
func TestDoorStartHoldsItsGeneration(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	doorImageFake(t, dir)
	write(t, filepath.Join(dir, "sudo"), "#!/bin/sh\nshift 5\n[ \"$1\" = real ] || exit 1\nprintf '%s\\n' \"$2\"\n", 0o755)
	private := "registry.example.com/blog/private"
	p1 := fakeManifest(t, dir, plainManifest("private"), private+":1")
	write(t, filepath.Join(dir, "store"), private+"@"+p1+"|sha256:p1|"+private+"@"+p1+"||{}\n", 0o644)
	doorDir := filepath.Join(dir, "door")
	write(t, door.GenerationCounterOf(doorDir, "shop"), "7\n", 0o600)
	gen := door.GenerationLockOf(doorDir, "shop", 7)
	probe := `perl -e 'use Fcntl ":flock"; open(my $f, "<", $ARGV[0]) or exit 2; exit(flock($f, LOCK_EX|LOCK_NB) ? 0 : 1)' "$FAKE_PROBE"`
	vet, seen := filepath.Join(dir, "vet"), filepath.Join(dir, "seen")
	write(t, vet, "#!/bin/sh\ncat >/dev/null\nFAKE_PROBE="+gen+"\n"+probe+"; echo \"$? $DEVOPSY_DOOR_GENERATIONS\" >"+seen+"\n", 0o755)
	file, _ := json.Marshal(map[string]any{"name": "shop-prod", "services": map[string]any{"web": map[string]any{
		"image": private + ":1", "user": "10001:10001", "security_opt": []any{"no-new-privileges"}, "labels": map[string]any{"vetted.x": "1"},
	}}})
	c := exec.Command(os.Args[0], "-test.run", "^$")
	c.Env = append(os.Environ(), "DEVOPSY_TEST_DOOR_COMPOSE="+dir, "DEVOPSY_TEST_DOOR_VERB=up -d", "DEVOPSY_TEST_DOOR_FILE="+string(file),
		"DEVOPSY_TEST_DOOR_VET="+vet, "DEVOPSY_TEST_DOOR_GENERATIONS="+doorDir, "FAKE_PROBE="+gen, "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := c.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "ARGS: compose ") {
		t.Fatalf("the door did not exec compose (%v):\n%s", err, out)
	}
	// 1 is a probe that finds it held.
	if got := readString(seen); got != "1 "+door.GenerationsDirOf(doorDir)+"\n" {
		t.Errorf("the vet found the generation and the directory as %q", got)
	}
	if !strings.Contains(string(out), "\nPROBE: 1\n") {
		t.Errorf("compose ran with its generation free:\n%s", out)
	}
	if !probeFree(t, gen) {
		t.Error("the generation stayed held after compose ended")
	}
}

// --gc lists a project's lock files below its counter, and its removal sweeps those no start
// holds, keeping one a start holds and the counter's own. It lists the whole record of a
// project no live project user's (a bump racing a destroy's last step makes it again), and
// removes it when the live users' list still has none of it then.
func TestGCSweepsEndedStarts(t *testing.T) {
	t.Parallel()
	doorDir := filepath.Join(t.TempDir(), "door")
	g := &gcScope{gens: generations{doorDir: doorDir}}
	write(t, door.LiveUsersOf(doorDir), "devopsy-shop shop 00000000000000aa\n", 0o600)
	for _, project := range []string{"blog", "news"} {
		write(t, door.GenerationCounterOf(doorDir, project), "2\n", 0o600)
		write(t, door.GenerationLockOf(doorDir, project, 1), "", 0o600)
	}
	write(t, door.GenerationCounterOf(doorDir, "shop"), "3\n", 0o600)
	for _, n := range []uint64{0, 1, 2, 3} {
		write(t, door.GenerationLockOf(doorDir, "shop", n), "", 0o600)
	}
	held, err := pathlock.Take(door.GenerationLockOf(doorDir, "shop", 1), "", syscall.LOCK_SH, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if drained, err := g.gens.drained(); err != nil || drained["shop"] != 3 {
		t.Errorf("listed %v (%v), want shop's 3 below its counter", drained, err)
	}
	if gone, err := g.gens.gone(); err != nil || !slices.Equal(gone, []string{"blog", "news"}) {
		t.Errorf("listed %v gone (%v), want blog and news", gone, err)
	}
	// news is a live project user's again by the removal: kept.
	write(t, door.LiveUsersOf(doorDir), "devopsy-shop shop 00000000000000aa\ndevopsy-news news 00000000000000bb\n", 0o600)
	if code := g.remove(gcPlan{Starts: []gcStarts{{Project: "shop", Files: 3}, {Project: "blog", Gone: true}, {Project: "news", Gone: true}}}); code != 0 {
		t.Errorf("the removal: exit %d", code)
	}
	if fileExists(door.GenerationsOf(doorDir, "blog")) || !fileExists(door.GenerationCounterOf(doorDir, "news")) {
		t.Errorf("blog's record there: %v, news' gone: %v", fileExists(door.GenerationsOf(doorDir, "blog")), !fileExists(door.GenerationCounterOf(doorDir, "news")))
	}
	for n, want := range map[uint64]bool{0: false, 1: true, 2: false, 3: true} {
		if fileExists(door.GenerationLockOf(doorDir, "shop", n)) != want {
			t.Errorf("lock file %d there: %v, want %v", n, !want, want)
		}
	}
}
