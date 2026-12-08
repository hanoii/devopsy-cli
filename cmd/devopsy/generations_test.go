package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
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

// A bump whose wait for its project's mutex runs out refuses the start for now, in the wait's own
// words, the counter left as it was: a wait that ran out, doorWaitRanOut at a judge
// (startFailed).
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
	side.judging, side.byKind = true, true
	if code := side.vet(remote.DoorVet{Label: "vetted.*", Command: v}, nil); code != doorWaitRanOut ||
		!strings.Contains(said.String(), "devopsy: error: refused for now: the record of blog's starts still held by another request after 300ms: try again\n") ||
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
