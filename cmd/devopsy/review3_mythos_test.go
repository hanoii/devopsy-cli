package main

import (
	"bufio"
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// A vet's words are said whatever ends its run at the door: where a bump it asked for fails (the
// other project's record held past the wait, a refusal for now, startFailed), what the vet said
// is above the door's refusal, as it is above a verdict.
//
// Bug (review round 3, the vet's held words): the door's vet() returns before vetVerdict where a
// bump fails, as it does where the user is no longer asked for before a rerun, and the words the
// vet said, held for its verdict since they are no longer passed on as they come, are dropped:
// said nowhere and kept in no record, though they were the vet's reason.
func TestReview3MythosAVetsWordsAreSaidWhenItsBumpFails(t *testing.T) {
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

// A vet's refusal is recorded before the door says anything more to its caller: a vet that
// refuses and asks for a bump of a project whose record another request holds makes the door
// wait for that record, and by the time the caller reads of that wait the refusal is kept (its
// line of the refusals' log, its door-refused line), whether the vet's own or the bump's; with
// the door's stderr closed, the door ends with it kept. In a helper process, as the door is; the
// test holds the record until the door ended (closed), or until it has read the wait's line or
// the door's stderr to its end (read), so a door that says the wait only once it gave it up (ten
// seconds, generationsWait) passes after that long.
//
// Bug (review round 3, the vet's held words): the door honours a vet's bump lines between the
// vet's end and its verdict, and a bump that finds the other project's record held says its
// wait on the caller's pipe at once, the refusal the vet already gave by its exit recorded
// nowhere yet: a caller that closed that pipe ends the door at that line, the refusal in no
// record at all, and one that leaves it full holds it there, which is what holding the vet's
// words was to end. The vet's own wait, said past two seconds of its run, reaches the caller the
// same way.
func TestReview3MythosAVetsRefusalIsRecordedBeforeItsBumpsWaitIsSaid(t *testing.T) {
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
			waited, kept1 := false, false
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
						// The caller has the door's word of its wait: what was refused is kept by now.
						waited, kept1 = true, recorded()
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
			if waited && !kept1 {
				t.Errorf("the door said its wait for a bump on its caller's pipe with the vet's refusal not recorded yet: a caller that closed or filled that pipe keeps it from being recorded, said:\n%s", strings.Join(said, "\n"))
			}
		})
	}
}
