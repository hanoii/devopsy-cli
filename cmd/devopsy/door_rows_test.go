package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/setup"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// A caller's PATH would choose the docker the door runs, and its HOME the config it obeys.
// What the caller's session carries for its hints (the door's sudo keeps it) is read before
// the environment is cleared, so the door's remedies have it and nothing it starts sees it.
//
// Not parallel: it clears the environment.
func TestDoorEnvironmentIsItsOwn(t *testing.T) {
	saved := os.Environ()
	t.Cleanup(func() {
		os.Clearenv()
		for _, kv := range saved {
			k, v, _ := strings.Cut(kv, "=")
			os.Setenv(k, v)
		}
	})
	for k, v := range map[string]string{
		"PATH": "/tmp/evil", "HOME": "/tmp/evil", "DOCKER_HOST": "tcp://evil", "DOCKER_CONFIG": "/tmp/evil",
		"XDG_CONFIG_HOME": "/tmp/evil", "COMPOSE_FILE": "/tmp/evil", "BUILDKIT_HOST": "tcp://evil", "LD_PRELOAD": "/tmp/evil",
		remote.CommandEnv: "devopsy @box restart web", remote.AddressEnv: "box", remote.HintAddressEnv: "devopsy@vm1:prod",
	} {
		os.Setenv(k, v)
	}
	home, asked, err := doorEnvironment()
	if err != nil {
		t.Fatal(err)
	}
	if want := (remote.Session{Command: "devopsy @box restart web", Address: "box", Hint: "devopsy@vm1:prod"}); asked != want {
		t.Errorf("the session read %+v, want %+v", asked, want)
	}
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	if home != u.HomeDir || os.Getenv("HOME") != u.HomeDir {
		t.Errorf("HOME is %q, this user's is %q", os.Getenv("HOME"), u.HomeDir)
	}
	if strings.Contains(os.Getenv("PATH"), "evil") {
		t.Errorf("PATH is the caller's: %s", os.Getenv("PATH"))
	}
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if k != "PATH" && k != "HOME" {
			t.Errorf("%s came through", kv)
		}
	}
}

// doorRecord keeps each refusal on one line: what was refused holds a caller's words, and a
// newline there would be a line of the log's own, naming whoever it likes. What a leaked key
// tried is worth having only if it cannot write the log. Each line starts with its time, UTC,
// so an admin tells the refusal just seen from older ones; who asked is sudo's word, the
// reason and the arguments quoted (%q).
//
// Not parallel: it sets doorLog and doorWho.
func TestDoorLogKeepsACallersWordsOnOneLine(t *testing.T) {
	log := filepath.Join(t.TempDir(), "refused.log")
	savedLog, savedWho := doorLog, doorWho
	t.Cleanup(func() { doorLog, doorWho = savedLog, savedWho })
	doorLog, doorWho = log, "devopsy-shop"
	side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", Space: t.TempDir()}}
	if code := side.request("", []string{"run", "x"}); code != 2 {
		t.Fatalf("the control: %d", code)
	}
	if got, _ := os.ReadFile(log); !regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ\tdevopsy-shop\t`).Match(got) || strings.Count(string(got), "\n") != 1 {
		t.Fatalf("the control: a refusal is one line, its time in UTC, then who: %q", got)
	}
	if code := side.request("", []string{"run", "x\ndevopsy-other\trefused: forged"}); code != 2 {
		t.Fatalf("exit %d", code)
	}
	got, _ := os.ReadFile(log)
	if n := strings.Count(string(got), "\n"); n != 2 {
		t.Errorf("two refusals, %d lines:\n%s", n, got)
	}
	for _, line := range strings.Split(string(got), "\n") {
		if f := strings.Split(line, "\t"); len(f) > 1 && f[1] == "devopsy-other" {
			t.Errorf("a line forged in another's name: %q", line)
		}
	}
}

// A door's vet refuses by anything but 0, a missing program included (TestDoorVetVerdicts has
// how each is said); it reads what compose
// would run, its build block gone and its images pinned, with the project in
// DEVOPSY_DOOR_PROJECT, its id in DEVOPSY_DOOR_PROJECT_ID and the live users' list in
// DEVOPSY_DOOR_USERS, and says in the log. Case does not get a label past it.
//
// Not parallel: it sets doorLog and doorWho, and PATH (doorFakes).
func TestDoorVetSeesWhatComposeRuns(t *testing.T) {
	doorFakes(t)
	dir := t.TempDir()
	log := filepath.Join(dir, "refused.log")
	savedLog, savedWho := doorLog, doorWho
	t.Cleanup(func() { doorLog, doorWho = savedLog, savedWho })
	doorLog, doorWho = log, "devopsy-shop"
	tree := filepath.Join(dir, "tree")
	if err := os.MkdirAll(filepath.Join(tree, "prod"), 0o755); err != nil {
		t.Fatal(err)
	}
	seen := filepath.Join(dir, "seen")
	// Docker answers the door's look at what runs, which has nothing of another's, and the
	// claim of the image (doorImageFake): its registry serves busybox:1.37, and the build's
	// name is on disk.
	docker := doorImageFake(t, dir)
	b1 := fakeManifest(t, dir, plainManifest("busybox"), "busybox:1.37")
	write(t, filepath.Join(dir, "store"), "devopsy.internal/shop-prod/web|sha256:b1||devopsy.internal/shop-prod/web|{}\n", 0o644)
	vet := filepath.Join(dir, "vet")
	if err := testfile.Write(vet, []byte("#!/bin/sh\ncat >"+seen+"\necho \"$DEVOPSY_DOOR_PROJECT $DEVOPSY_DOOR_PROJECT_ID $DEVOPSY_DOOR_USERS\" >"+seen+".project\necho no >&2\nexit 2\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	file := func(label string) map[string]any {
		return map[string]any{"name": "shop-prod", "services": map[string]any{
			"web": map[string]any{
				"image": "shop-web:1", "user": "10001:10001", "security_opt": []any{"no-new-privileges"},
				"build":  map[string]any{"context": "/etc", "ssh": []any{"default"}},
				"labels": map[string]any{label: "1"},
			},
			"db": map[string]any{"image": "busybox:1.37", "user": "10001:10001", "security_opt": []any{"no-new-privileges"}},
		}}
	}
	side := func(command string) *doorSide {
		return &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", Space: filepath.Join(dir, "space"), Tree: tree}, claims: testShopClaims,
			vets: []remote.DoorVet{{Label: "vetted.*", Command: command}}, real: docker, imagesRoot: dir,
			projectID: "0123456789abcdef", liveUsers: filepath.Join(dir, "live-users")}
	}
	for _, label := range []string{"vetted.x", "VETTED.X", "Vetted.Host"} {
		if err := os.Remove(seen); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		if code := side(vet).compose("", file(label), "", filepath.Join(tree, "prod"), []string{"up", "-d"}); code != 2 {
			t.Errorf("%s: exit %d", label, code)
		}
		got, err := os.ReadFile(seen)
		if err != nil {
			t.Errorf("%s: the vet was not asked: %v", label, err)
			continue
		}
		// The build goes by the id of devopsy's name for it, the claimed image pinned, and
		// neither is pulled at the start.
		if strings.Contains(string(got), "/etc") || strings.Contains(string(got), `"build"`) || !strings.Contains(string(got), `"web":{"image":"sha256:b1"`) || !strings.Contains(string(got), `"busybox:1.37@`+b1+`"`) || strings.Count(string(got), `"pull_policy":"never"`) != 2 {
			t.Errorf("%s: the vet read what compose will not run: %s", label, got)
		}
		// Whose file it is, for a vet that judges by project, and who else is live.
		if got := strings.TrimSpace(readString(seen + ".project")); got != "shop 0123456789abcdef "+filepath.Join(dir, "live-users") {
			t.Errorf("%s: the vet was told the project, its id and the live users are %q", label, got)
		}
	}
	if got, _ := os.ReadFile(log); !strings.Contains(string(got), "refused: the vet "+vet+" exited 2: no") {
		t.Errorf("not logged: %s", got)
	}
	if code := side(filepath.Join(dir, "missing")).compose("", file("vetted.x"), "", filepath.Join(tree, "prod"), []string{"up", "-d"}); code != 2 {
		t.Errorf("a vet that is not there: exit %d", code)
	}
}

// One read of the rendered file, gone after it: whatever a second document or a repeated key
// says, what goes on is what was checked, and a large number stays as written. A file past
// what the door reads of one (maxRendered) is refused, read no further.
//
// Not parallel: it sets PATH.
func TestDoorTakesTheFileOnce(t *testing.T) {
	bin := t.TempDir()
	sudo := "#!/bin/sh\nshift 6\ncat \"$1\" && rm \"$1\"\n"
	if err := testfile.Write(filepath.Join(bin, "sudo"), []byte(sudo), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	dir := t.TempDir()
	path := filepath.Join(dir, "f")
	body := `{"name":"other-prod","name":"shop-prod","big":123456789012345678901234567890}{"name":"other-prod"}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := takeFile("devopsy-shop", path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if file["name"] != "shop-prod" {
		t.Errorf("name %v", file["name"])
	}
	if got := fmt.Sprint(file["big"]); got != "123456789012345678901234567890" {
		t.Errorf("a large number became %s", got)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the file stays: %v", err)
	}
	huge := `{"name":"shop-prod","x":"` + strings.Repeat("a", maxRendered) + `"}`
	for name, body := range map[string]string{"not json": "services: {}\n", "a list": "[1]", "nothing": "", "past the cap": huge} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := takeFile("devopsy-shop", path, nil); err == nil {
			t.Errorf("%s is taken", name)
		}
	}
	if _, err := takeFile("devopsy-shop", filepath.Join(dir, "gone"), nil); err == nil {
		t.Error("no file is taken")
	}
}

func oldDir(t *testing.T, path string, age time.Duration) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
	then := time.Now().Add(-age)
	if err := os.Chtimes(path, then, then); err != nil {
		t.Fatal(err)
	}
}

// A killed door's work goes a day on, its own project's, and what is younger stays: it may
// be running.
func TestDoorSweepsItsOwnWork(t *testing.T) {
	t.Parallel()
	space := t.TempDir()
	work := filepath.Join(space, "work")
	old, young, other := filepath.Join(work, "shop-1"), filepath.Join(work, "shop-2"), filepath.Join(work, "other-1")
	oldDir(t, old, 25*time.Hour)
	oldDir(t, young, time.Hour)
	oldDir(t, other, 25*time.Hour)
	side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", Space: space}, real: "/bin/false"}
	side.sweepWork()
	if exists(old) {
		t.Error("its work a day old stays")
	}
	if !exists(young) {
		t.Error("its work of an hour ago went")
	}
	if !exists(other) {
		t.Error("another project's work went")
	}
}

// sweepWork leaves a longer project's work (OwnName): names are flat, so by the prefix
// <project>- alone shop would sweep shop-eu's, whose container may still read it.
func TestDoorSweepLeavesALongerProject(t *testing.T) {
	t.Parallel()
	space := t.TempDir()
	other := filepath.Join(space, "work", "shop-eu-1")
	oldDir(t, other, 25*time.Hour)
	side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", Space: space, Others: []string{"shop-eu"}}, real: "/bin/false"}
	side.sweepWork()
	if !exists(other) {
		t.Error("shop swept shop-eu's work")
	}
}

// sealedFake is a docker that says this project's container holds source, and another's holds
// other, each mounted at /x.
func sealedFake(t *testing.T, source, other string) string {
	t.Helper()
	fake := filepath.Join(t.TempDir(), "docker")
	script := `#!/bin/sh
case "$1" in
  ps) echo 'mine shop-prod'; echo 'theirs other-prod' ;;
  inspect) for last; do :; done
    case "$last" in
      mine) echo '[{"Source":"` + source + `","Destination":"/x"}]' ;;
      theirs) echo '[{"Source":"` + other + `","Destination":"/x"}]' ;;
    esac ;;
esac
`
	if err := testfile.Write(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return fake
}

// Sealed copies go once no container holds them, an hour old: not while one holds it, not
// sooner, and another project's holding says nothing of this one's.
func TestDoorPrunesSealedCopies(t *testing.T) {
	t.Parallel()
	space := t.TempDir()
	sealed := filepath.Join(space, "sealed", "shop")
	held, free, young, heldOther := filepath.Join(sealed, "held"), filepath.Join(sealed, "free"), filepath.Join(sealed, "young"), filepath.Join(sealed, "other")
	oldDir(t, held, 2*time.Hour)
	oldDir(t, free, 2*time.Hour)
	oldDir(t, young, time.Minute)
	oldDir(t, heldOther, 2*time.Hour)
	side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", Space: space}, real: sealedFake(t, held+"/x", heldOther+"/x")}
	side.pruneSealed()
	if !exists(held) {
		t.Error("a copy a container holds went")
	}
	if exists(free) {
		t.Error("a copy nothing holds stays")
	}
	if !exists(young) {
		t.Error("a copy of a minute ago went: a release may be about to hold it")
	}
	if exists(heldOther) {
		t.Error("a copy held only by what is not this project's stays")
	}
}

// pruneSealed sweeps the .seal- a door killed while sealing leaves behind, as sweepWork
// leaves nothing in <space>/work: nothing else sweeps it, and every killed request would
// add a copy of the release.
func TestDoorPrunesAKilledSeal(t *testing.T) {
	t.Parallel()
	space := t.TempDir()
	left := filepath.Join(space, "sealed", "shop", ".seal-1")
	oldDir(t, left, 25*time.Hour)
	side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", Space: space}, real: sealedFake(t, "/none", "/none")}
	side.pruneSealed()
	if exists(left) {
		t.Error("a killed door's sealed copy stays for good")
	}
}

// A sealed copy goes by what it holds: another of anything it holds is another copy, or a
// project's change would run on its last one.
func TestContentHashSeesWhatACopyHolds(t *testing.T) {
	t.Parallel()
	make := func(t *testing.T, change func(root string)) string {
		t.Helper()
		root := filepath.Join(t.TempDir(), "x")
		if err := os.MkdirAll(filepath.Join(root, "d"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "d", "f"), []byte("a"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("t", filepath.Join(root, "l")); err != nil {
			t.Fatal(err)
		}
		change(root)
		sum, err := contentHash(root)
		if err != nil {
			t.Fatal(err)
		}
		return sum
	}
	same := make(t, func(string) {})
	if again := make(t, func(string) {}); again != same {
		t.Fatal("the control: the same content, two sums")
	}
	for what, change := range map[string]func(string){
		"a file's bytes": func(r string) { _ = os.WriteFile(filepath.Join(r, "d", "f"), []byte("b"), 0o644) },
		"a file's mode":  func(r string) { _ = os.Chmod(filepath.Join(r, "d", "f"), 0o755) },
		// A release that closes a directory to others, or opens one.
		"a directory's mode":   func(r string) { _ = os.Chmod(filepath.Join(r, "d"), 0o700) },
		"a file's special bit": func(r string) { _ = os.Chmod(filepath.Join(r, "d", "f"), 0o644|os.ModeSetuid) },
		"a link's end": func(r string) {
			_ = os.Remove(filepath.Join(r, "l"))
			_ = os.Symlink("u", filepath.Join(r, "l"))
		},
		"a file for a link": func(r string) {
			_ = os.Remove(filepath.Join(r, "l"))
			_ = os.WriteFile(filepath.Join(r, "l"), []byte("t"), 0o777)
		},
		"a file more": func(r string) { _ = os.WriteFile(filepath.Join(r, "n"), nil, 0o644) },
	} {
		if make(t, change) == same {
			t.Errorf("%s: the same sum", what)
		}
	}
}

// Ids no container runs as, whatever else is on the server: the deploy user's from its passwd
// entry, never the door's own process ids (its group is sudo's -g, devopsy-door, so its gid
// is not the deploy user's), the door's users', and a user that is gone is no error.
func TestHostIDs(t *testing.T) {
	t.Parallel()
	deploy := &user.User{Uid: "1234", Gid: "4321"}
	ids := hostIDs(deploy, []string{"root", "no-such-user-here"})
	for _, want := range []int{1234, 4321, 0} {
		if !slices.Contains(ids, want) {
			t.Errorf("%d is not in %v", want, ids)
		}
	}
	if fi, err := os.Stat(dockerSocket); err == nil {
		if st, ok := fi.Sys().(*syscall.Stat_t); ok && !slices.Contains(ids, int(st.Gid)) {
			t.Errorf("the socket's group is not in %v", ids)
		}
	}
}

// The deploy user a project user's door asks through sudo is the one the server's record names,
// as every script takes it, whoever owns the binary (root, for one installed as root, which
// sudo's rules never name: "a password is required"); the binary's owner only on a server with
// no record; and a record that does not read is an error, never a guess.
func TestDeployUserIsTheRecordsElseTheBinarysOwner(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	binary := filepath.Join(root, "usr/local/lib/devopsy/devopsy")
	write(t, binary, "", 0o755)
	me := strconv.Itoa(os.Getuid())
	write(t, filepath.Join(root, "etc/passwd"), "owner:x:"+me+":"+me+"::/home/owner:/bin/sh\n"+
		"app:x:61000:61000::/home/app:/bin/sh\n", 0o644)
	h := setupHost{root: root}
	record := filepath.Join(root, setup.DeployUserFile)
	for _, c := range []struct{ name, record, want string }{
		{"no record", "", "owner"},
		{"a record", "app\n", "app"},
		{"a record naming no user", "ops\n", ""},
		{"a record of two", "app\nowner\n", ""},
	} {
		os.Remove(record)
		if c.record != "" {
			write(t, record, c.record, 0o644)
		}
		got, err := deployUserOf(h, binary)
		if got != c.want || (err != nil) != (c.want == "") {
			t.Errorf("%s: deploy user %q (%v), want %q", c.name, got, err, c.want)
		}
	}
}

// The door runs only as the deploy user its client asks sudo for (deployUserOf): with a binary
// root owns (one copied in as root) and a record naming the deploy user, the door runs with both
// its uids the recorded user's, and refuses its binary's owner and a caller holding only one of
// them, offering the request again as the recorded user.
func TestDoorRunsAsTheRecordedDeployUser(t *testing.T) {
	t.Parallel()
	// A binary root owns: one of the system's.
	binary := "/bin/sh"
	if _, uid, ok := binaryOwnerOf(binary); !ok || uid != 0 {
		t.Skipf("%s is not root's here", binary)
	}
	root := t.TempDir()
	write(t, filepath.Join(root, "etc/passwd"), "root:x:0:0::/root:/bin/sh\n"+
		"app:x:61000:61000::/home/app:/bin/sh\nops:x:61001:61001::/home/ops:/bin/sh\n", 0o644)
	write(t, filepath.Join(root, setup.DeployUserFile), "app\n", 0o644)
	h := setupHost{root: root}
	if err := doorAsOwner(h, binary, 61000, 61000, []string{"uids"}); err != nil {
		t.Errorf("the recorded deploy user refused: %v", err)
	}
	for _, ids := range [][2]int{{0, 0}, {61001, 61001}, {61001, 61000}, {61000, 61001}} {
		err := doorAsOwner(h, binary, ids[0], ids[1], []string{"uids"})
		var f *report.Failure
		if !errors.As(err, &f) {
			t.Errorf("uid %d, euid %d: %v, want a refusal", ids[0], ids[1], err)
			continue
		}
		if len(f.Remedies) != 1 || len(f.Remedies[0].Cmds) != 1 || !strings.HasPrefix(f.Remedies[0].Cmds[0], "sudo -u app -g "+remote.DoorRunGroup+" ") {
			t.Errorf("uid %d, euid %d: the request offered again: %+v", ids[0], ids[1], f.Remedies)
		}
	}
}

// The door's questions, on what each says of a path a project user chose: what comes back
// is believed only where every part is the deploy user's.
//
// Not parallel: it sets PATH (doorFakes).
func TestDoorEntriesAndClonesOutOfTheirPlace(t *testing.T) {
	doorFakes(t)
	root := t.TempDir()
	space, tree := filepath.Join(root, "space"), filepath.Join(root, "tree")
	mnt := filepath.Join(space, "mnt", "shop-prod")
	if err := os.MkdirAll(mnt, 0o755); err != nil {
		t.Fatal(err)
	}
	side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", Space: space, Tree: tree, Others: []string{"shop-eu"}}}
	if code := side.entry(mnt, "data", false); code != 0 || !exists(filepath.Join(mnt, "data")) {
		t.Fatalf("the control: an entry of its own, exit %d", code)
	}
	for what, args := range map[string][2]string{
		"another's mnt":      {filepath.Join(space, "mnt", "other-prod"), "x"},
		"a longer project's": {filepath.Join(space, "mnt", "shop-eu-prod"), "x"},
		"a walking entry":    {mnt, "../x"},
		"a dotted entry":     {mnt, ".."},
		"a nested entry":     {mnt, "a/b"},
		"its tree for a mnt": {filepath.Join(tree, "shop-prod"), "x"},
		"all of mnt":         {filepath.Join(space, "mnt"), "x"},
	} {
		if err := os.MkdirAll(args[0], 0o755); err != nil {
			t.Fatal(err)
		}
		if code := side.entry(args[0], args[1], false); code == 0 {
			t.Errorf("%s: an entry made at %s/%s", what, args[0], args[1])
		}
	}
	clones := side.policy.Clones()
	if code := side.clone(filepath.Join(tree, "prod", "snapshots", ".clone")); code != 0 {
		t.Fatalf("the control: a clone's directory, exit %d", code)
	}
	if code := side.mark(filepath.Join(clones, "x"), "id1"); code == 0 {
		t.Error("a mark in a directory that is not there")
	}
	for what, path := range map[string]string{
		"another's clones": filepath.Join(space, "clones", "other", "x"),
		"its own tree's":   "/etc",
		"a walking name":   clones + "/../other",
	} {
		if code := side.clone(path); code == 0 {
			t.Errorf("clone: %s: %s", what, path)
		}
	}
	for what, args := range map[string][2]string{
		"another's clones": {filepath.Join(space, "clones", "other", "x"), "id1"},
		"its tree":         {filepath.Join(tree, "x"), "id1"},
		"a walking id":     {clones, "../x"},
	} {
		if code := side.mark(args[0], args[1]); code == 0 {
			t.Errorf("mark: %s: %v", what, args)
		}
	}
}

// What a file binds comes first, in its own mnt, closed: an `entries` on a file not yet
// checked can make nothing else, whatever it says it binds.
//
// Not parallel: it sets PATH (doorFakes).
func TestDoorBindEntriesStayInTheirMnt(t *testing.T) {
	doorFakes(t)
	space := t.TempDir()
	side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", Space: space, Others: []string{"shop-eu"}}}
	mnt := side.policy.Mnt("shop-prod")
	file := func(name string, sources ...string) map[string]any {
		var volumes []any
		for _, s := range sources {
			volumes = append(volumes, map[string]any{"type": "bind", "source": s, "target": "/x"})
		}
		return map[string]any{"name": name, "services": map[string]any{"web": map[string]any{"volumes": volumes}}}
	}
	if code := side.entries(file("shop-prod", mnt+"/data")); code != 0 || !exists(mnt+"/data") {
		t.Fatalf("the control: exit %d", code)
	}
	for _, f := range []map[string]any{
		file("shop-prod", mnt+"/a/b"),
		file("shop-prod", filepath.Join(space, "mnt", "other-prod", "x")),
		file("other-prod", filepath.Join(space, "mnt", "other-prod", "x")),
		file("shop-eu-prod", filepath.Join(space, "mnt", "shop-eu-prod", "x")),
		file("shop-prod", filepath.Join(space, "elsewhere")),
	} {
		side.entries(f)
	}
	for _, p := range []string{mnt + "/a", filepath.Join(space, "mnt", "other-prod"), filepath.Join(space, "mnt", "shop-eu-prod"), filepath.Join(space, "elsewhere")} {
		if exists(p) {
			t.Errorf("made %s", p)
		}
	}
}

// The file compose runs has no name: it holds a project's environment, and nothing of it
// stays on disk after compose, which reads it by its descriptor.
func TestDoorHandsComposeAFileWithNoName(t *testing.T) {
	t.Parallel()
	fd, err := unlinkedFile([]byte(`{"name":"shop-prod"}`))
	if err != nil {
		t.Fatal(err)
	}
	f := os.NewFile(uintptr(fd), "rendered")
	defer f.Close()
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil || st.Nlink != 0 {
		t.Errorf("the file has %d names (%v)", st.Nlink, err)
	}
	got := make([]byte, 64)
	n, err := f.ReadAt(got, 0)
	if string(got[:n]) != `{"name":"shop-prod"}` {
		t.Errorf("compose would read %q (%v)", got[:n], err)
	}
	// It survives the door's exec into compose.
	if flags, err := unix.FcntlInt(uintptr(fd), syscall.F_GETFD, 0); err != nil || flags&syscall.FD_CLOEXEC != 0 {
		t.Errorf("the descriptor closes at the exec: %d (%v)", flags, err)
	}
}

// A project's registry logins reach Docker as their auth values alone, in a directory of
// the door's: Docker's CLI runs the helpers and plugins a config names, as whoever runs it,
// here the deploy user. An identity token is no login of the door's.
//
// Not parallel: it sets PATH, for a sudo that reads as the project user would.
func TestDoorLoginsAreTheirAuthsAlone(t *testing.T) {
	bin := t.TempDir()
	write(t, filepath.Join(bin, "sudo"), "#!/bin/sh\nshift 5\n[ \"$1\" = cat ] || exit 1\nexec cat \"$2\"\n", 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	config := filepath.Join(t.TempDir(), "config.json")
	write(t, config, `{"auths":{"registry.example.com":{"auth":"YWxpY2U6czNjcmV0","identitytoken":"t0ken","email":"a@example.com"}},
	  "credsStore":"evil","credHelpers":{"registry.example.com":"evil"},"cliPluginsExtraDirs":["/home/devopsy-shop/plugins"],
	  "plugins":{"compose":{"x":"y"}},"proxies":{"default":{"httpProxy":"http://evil"}},"currentContext":"evil","aliases":{"builder":"evil"}}`, 0o600)
	side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", Space: t.TempDir()}}
	dir, err := side.logins(config)
	if err != nil {
		t.Fatal(err)
	}
	if dir != filepath.Join(side.policy.Space, "logins", "shop") {
		t.Errorf("the logins are in %s", dir)
	}
	if got := readString(filepath.Join(dir, "config.json")); got != `{"auths":{"registry.example.com":{"auth":"YWxpY2U6czNjcmV0"}}}` {
		t.Errorf("Docker's config for the project:\n%s", got)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Errorf("beside the config: %v", entries)
	}
	if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("the directory's mode: %v (%v)", fi.Mode(), err)
	}
	// A config that is not there, or is no JSON, is no login: never the last one's. Each is
	// another request (one is read once per request).
	for _, c := range []string{filepath.Join(t.TempDir(), "none"), bin + "/sudo"} {
		if _, err := (&doorSide{policy: side.policy}).logins(c); err != nil {
			t.Fatal(err)
		}
		if got := readString(filepath.Join(dir, "config.json")); got != `{"auths":{}}` {
			t.Errorf("with %s for a config, Docker's:\n%s", c, got)
		}
	}
}

// What the door makes in its space is closed to every other user, whatever modes a container
// gives the files inside: a mnt and the clones reached by this project user through an ACL
// that lets it read and enter, never write, an entry written inside by it, and the sealed
// copies and its work by nobody else at all. A mnt's name comes from where the environment
// is in the user's tree. The door's group, which owns all it makes (doorDir), is given
// nothing anywhere, and others only a way through the directories every project user goes
// through: a walk of the space fails on any other bit, the ACLs (a fake's here) giving what
// a container reads.
//
// Not parallel: it sets PATH (doorFakes).
func TestDoorSpaceIsClosedToOthers(t *testing.T) {
	acl, _ := doorFakes(t)
	root := t.TempDir()
	space, tree := filepath.Join(root, "space"), filepath.Join(root, "tree")
	if err := os.MkdirAll(filepath.Join(tree, "prod", "conf"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := testfile.Write(filepath.Join(tree, "prod", "conf", "app.ini"), []byte("a=b\n"), 0o664); err != nil {
		t.Fatal(err)
	}
	side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", Space: space, Tree: tree}}
	mnt := side.policy.Mnt("shop-prod")
	if code := side.mnt(filepath.Join(tree, "prod")); code != 0 {
		t.Fatalf("mnt: exit %d", code)
	}
	if code := side.mnt(filepath.Join(tree, "eu", "prod")); code != 0 {
		t.Fatalf("an instance's mnt: exit %d", code)
	}
	if code := side.entry(mnt, "data", false); code != 0 {
		t.Fatalf("entry: exit %d", code)
	}
	if code := side.entry(mnt, "app.ini", true); code != 0 {
		t.Fatalf("a file's entry: exit %d", code)
	}
	if code := side.clone(filepath.Join(tree, "prod", "snapshots", ".clone")); code != 0 {
		t.Fatalf("clone: exit %d", code)
	}
	clones, _ := os.ReadDir(side.policy.Clones())
	if len(clones) != 1 {
		t.Fatalf("the clones: %v", clones)
	}
	clone := filepath.Join(side.policy.Clones(), clones[0].Name())
	if code := side.mark(clone, "1"); code != 0 {
		t.Fatalf("mark: exit %d", code)
	}
	sealed, err := side.Seal(filepath.Join(tree, "prod", "conf"))
	if err != nil {
		t.Fatal(err)
	}
	work, err := side.WorkDir()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (&doorSide{policy: side.policy, proxy: testProxy}).noLogins(); err != nil {
		t.Fatal(err)
	}
	if _, err := side.emptyConfig(); err != nil {
		t.Fatal(err)
	}
	if err := writeAuths(door.LoginsDirOf(space, "shop"), nil, nil); err != nil {
		t.Fatal(err)
	}
	through := regexp.MustCompile(`^(mnt|clones|work)$`)
	read := regexp.MustCompile(`^sealed/shop/[^/]+/x(/|$)`)
	walked := 0
	err = filepath.WalkDir(space, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == space {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(space, p)
		mode := fi.Mode().Perm()
		walked++
		switch {
		case mode&0o070 != 0:
			t.Errorf("%s gives the door's group %v", rel, mode)
		case mode&0o007 == 0:
		case through.MatchString(rel) && mode&0o007 == 0o001:
		case read.MatchString(rel) && mode&0o002 == 0:
		default:
			t.Errorf("%s gives others %v", rel, mode)
		}
		return nil
	})
	if err != nil || walked < 15 {
		t.Fatalf("the walk of the space: %d paths (%v)", walked, err)
	}
	if fi, err := os.Stat(filepath.Join(sealed, "app.ini")); err != nil || fi.Mode().Perm() != 0o604 {
		t.Errorf("a sealed copy's file, which a container reads as others: %v (%v)", fi.Mode(), err)
	}
	got := strings.Split(strings.TrimSpace(readString(acl)), "\n")
	// An entry's ACL is set under the name it is made under, before its own (makeEntry).
	dirACL := "-m u:devopsy-shop:rwX,g::-,o::rX -d -m u:devopsy-shop:rwX,g::-,o::rX " + mnt + "/"
	fileACL := "-m u:devopsy-shop:rw,g::-,o::r " + mnt + "/"
	for i, l := range got {
		switch {
		case strings.HasPrefix(l, dirACL+entryTempPrefix):
			got[i] = dirACL + "data"
		case strings.HasPrefix(l, fileACL+entryTempPrefix):
			got[i] = fileACL + "app.ini"
		}
	}
	want := []string{
		"-m u:devopsy-shop:rX,g::-,o::- " + mnt,
		"-m u:devopsy-shop:rX,g::-,o::- " + side.policy.Mnt("shop-eu-prod"),
		"-m u:devopsy-shop:rwX,g::-,o::rX -d -m u:devopsy-shop:rwX,g::-,o::rX " + mnt + "/data",
		"-m u:devopsy-shop:rw,g::-,o::r " + mnt + "/app.ini",
		"-m u:devopsy-shop:rX,g::-,o::- " + side.policy.Clones(),
		"-m u:devopsy-shop:rX,g::-,o::- -d -m u:devopsy-shop:rX,g::-,o::- " + side.policy.Clones(),
		"-m u:devopsy-shop:rX,g::-,o::- " + clone,
		"-m u:devopsy-shop:r,g::-,o::- " + filepath.Join(clone, remote.SnapshotComplete),
		"-m u:devopsy-shop:rX,g::-,o::- " + work,
	}
	if !slices.Equal(got, want) {
		t.Errorf("what the project user was given:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if strings.Contains(readString(acl), filepath.Dir(sealed)) || strings.Contains(readString(acl), side.policy.Sealed()) {
		t.Errorf("the project user was given the sealed copies:\n%s", readString(acl))
	}
}

// A sealed copy keeps what others may read of the release, never their write nor anything for
// the door's group: a file of the release made 0666, or a directory 0777, lands in
// <space>/sealed readable by others alone. GNU tar, as the door runs it.
//
// Not parallel: it sets PATH (doorFakes).
func TestDoorSealedCopyGivesOthersNoWrite(t *testing.T) {
	if out, err := exec.Command("tar", "--version").Output(); err != nil || !strings.Contains(string(out), "GNU tar") {
		t.Skip("no GNU tar")
	}
	doorFakes(t)
	root := t.TempDir()
	tree := filepath.Join(root, "tree")
	conf := filepath.Join(tree, "prod", "conf")
	if err := os.MkdirAll(filepath.Join(conf, "open"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := testfile.Write(filepath.Join(conf, "app.ini"), []byte("a=b\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	for p, m := range map[string]fs.FileMode{filepath.Join(conf, "app.ini"): 0o666, filepath.Join(conf, "open"): 0o777} {
		if err := os.Chmod(p, m); err != nil {
			t.Fatal(err)
		}
	}
	side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", Space: filepath.Join(root, "space"), Tree: tree}}
	sealed, err := side.Seal(conf)
	if err != nil {
		t.Fatal(err)
	}
	_ = filepath.WalkDir(sealed, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if fi, err := d.Info(); err == nil && fi.Mode().Perm()&0o022 != 0 {
			rel, _ := filepath.Rel(sealed, p)
			t.Errorf("the sealed copy's %q is %v: writable by others or the door's group", rel, fi.Mode().Perm())
		}
		return nil
	})
}

// A space an older door made, with its group's bits (0755, 0750, a sealed copy's 0664), loses
// them at the next request that reaches each part: the shared directories, the sealed copies'
// and each copy's files, never by a step of an upgrade. A directory with an ACL is its maker's
// to set (acl's g::-), never chmod's, which would set its mask.
//
// Not parallel: it sets PATH (doorFakes).
func TestDoorTightensWhatAnOlderDoorMade(t *testing.T) {
	doorFakes(t)
	root := t.TempDir()
	space, tree := filepath.Join(root, "space"), filepath.Join(root, "tree")
	if err := os.MkdirAll(filepath.Join(tree, "prod", "conf"), 0o755); err != nil {
		t.Fatal(err)
	}
	side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", Space: space, Tree: tree}, real: "docker", env: os.Environ()}
	old := filepath.Join(side.policy.Sealed(), "0123456789abcdef01234567")
	for dir, mode := range map[string]fs.FileMode{filepath.Join(space, "mnt"): 0o755, filepath.Join(space, "sealed"): 0o755, side.policy.Sealed(): 0o750, old: 0o755, filepath.Join(old, "x"): 0o775} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(dir, 0o700)
		if err := os.Chmod(dir, mode); err != nil {
			t.Fatal(err)
		}
	}
	if err := testfile.Write(filepath.Join(old, "x", "app.ini"), []byte("a=b\n"), 0o664); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(old, "x", "app.ini"), 0o664); err != nil {
		t.Fatal(err)
	}
	if code := side.mnt(filepath.Join(tree, "prod")); code != 0 {
		t.Fatalf("mnt: exit %d", code)
	}
	if _, err := side.Seal(filepath.Join(tree, "prod", "conf")); err != nil {
		t.Fatal(err)
	}
	side.pruneSealed()
	for _, p := range []string{filepath.Join(space, "mnt"), filepath.Join(space, "sealed"), side.policy.Sealed(), old, filepath.Join(old, "x"), filepath.Join(old, "x", "app.ini")} {
		if fi, err := os.Stat(p); err != nil || fi.Mode().Perm()&0o072 != 0 {
			rel, _ := filepath.Rel(space, p)
			t.Errorf("%s stays %v (%v)", rel, fi.Mode().Perm(), err)
		}
	}
}

// An entry the door made a directory, not knowing it is a file (as Docker would at up), is
// replaced by the file while it is empty; one that holds something stays, and is refused.
//
// Not parallel: it sets PATH (doorFakes).
func TestDoorReplacesAnEmptyDirectoryWithAFileEntry(t *testing.T) {
	doorFakes(t)
	space := t.TempDir()
	side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", Space: space, Tree: t.TempDir()}}
	mnt := side.policy.Mnt("shop-prod")
	if err := os.MkdirAll(mnt, 0o750); err != nil {
		t.Fatal(err)
	}
	for _, e := range []string{"app.ini", "full.ini"} {
		if code := side.entry(mnt, e, false); code != 0 {
			t.Fatalf("%s as a directory: exit %d", e, code)
		}
	}
	if err := os.WriteFile(filepath.Join(mnt, "full.ini", "kept"), []byte("data\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code := side.entry(mnt, "app.ini", true); code != 0 {
		t.Errorf("a file over its empty directory: exit %d", code)
	}
	if fi, err := os.Lstat(filepath.Join(mnt, "app.ini")); err != nil || !fi.Mode().IsRegular() {
		t.Errorf("the entry is no file: %v (%v)", fi, err)
	}
	if code := side.entry(mnt, "full.ini", true); code == 0 {
		t.Error("a file over a directory that holds something: taken")
	}
	if got := readString(filepath.Join(mnt, "full.ini", "kept")); got != "data\n" {
		t.Errorf("what the directory held: %q", got)
	}
	// A file entry there already stays as it is.
	if err := os.WriteFile(filepath.Join(mnt, "app.ini"), []byte("a=b\n"), 0o664); err != nil {
		t.Fatal(err)
	}
	if code := side.entry(mnt, "app.ini", true); code != 0 || readString(filepath.Join(mnt, "app.ini")) != "a=b\n" {
		t.Errorf("a file entry asked again (exit %d) holds %q", code, readString(filepath.Join(mnt, "app.ini")))
	}
}

// A removal the project user's rights do not take fails the request, naming what stays: what
// asked for it (a release's removal, a clone's) resumes it, and goes on only from one that went.
//
// Not parallel: it sets PATH (the fake sudo).
func TestDoorRemovalThatFailsFails(t *testing.T) {
	bin := t.TempDir()
	write(t, filepath.Join(bin, "sudo"), "#!/bin/sh\nshift 5\n[ \"$1\" = real ] && { printf '%s\\n' \"$2\"; exit 0; }\n[ \"$1\" = remove ] && exit 1\nexit 0\n", 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	tree := filepath.Join(t.TempDir(), "shop")
	side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", Tree: tree, Space: t.TempDir()}}
	if code := side.request("", []string{"run", "-v", tree + "/snapshots:/s", remote.UtilImage, "rm", "-rf", "/s/.clone"}); code == 0 {
		t.Error("a removal that failed passes for one")
	}
}

// What an older door made of an environment's mnt (0750 with group::r-x, <space>/mnt 0755) is
// closed at its next release: every request that binds it (entries, a start's compose) closes
// mnt and its parent, the environment's shared/mnt there already and its entry too.
//
// Not parallel: it sets PATH (doorFakes).
func TestDoorClosesAnEnvironmentsMntAlreadyThere(t *testing.T) {
	doorFakes(t)
	root := t.TempDir()
	side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", Space: filepath.Join(root, "space"), Tree: filepath.Join(root, "tree")}}
	mnt := side.policy.Mnt("shop-prod")
	entry := filepath.Join(mnt, "data")
	if err := os.MkdirAll(entry, 0o755); err != nil {
		t.Fatal(err)
	}
	// As an older door left them.
	for dir, mode := range map[string]os.FileMode{filepath.Dir(mnt): 0o755, mnt: 0o750} {
		defer os.Chmod(dir, 0o700)
		if err := os.Chmod(dir, mode); err != nil {
			t.Fatal(err)
		}
	}
	// What a release asks of the door for its binds, the environment's shared/mnt linked
	// already and its entry there.
	if code := side.entries(map[string]any{
		"name": "shop-prod",
		"services": map[string]any{"store": map[string]any{"volumes": []any{
			map[string]any{"type": "bind", "source": entry, "target": "/data"},
		}}},
	}); code != 0 {
		t.Fatalf("entries: exit %d", code)
	}
	for _, dir := range []string{filepath.Dir(mnt), mnt} {
		if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm()&0o072 != 0 {
			rel, _ := filepath.Rel(side.policy.Space, dir)
			t.Errorf("%s stays %v (%v)", rel, fi.Mode().Perm(), err)
		}
	}
}

// An existing environment's entries the deploy user owns get the ACL the door makes of one, its
// group nothing (a directory's default too), at each request that binds them.
//
// Not parallel: it sets PATH (doorFakes).
func TestDoorClosesAnExistingMntsEntries(t *testing.T) {
	acl, _ := doorFakes(t)
	space := t.TempDir()
	side := &doorSide{policy: door.Policy{Project: "shop", User: "devopsy-shop", Space: space}}
	mnt := side.policy.Mnt("shop-prod")
	entry := filepath.Join(mnt, "data")
	if err := os.MkdirAll(entry, 0o700); err != nil {
		t.Fatal(err)
	}
	for dir, mode := range map[string]fs.FileMode{filepath.Join(space, "mnt"): 0o755, mnt: 0o750, entry: 0o775} {
		if err := os.Chmod(dir, mode); err != nil {
			t.Fatal(err)
		}
	}
	file := map[string]any{"name": "shop-prod", "services": map[string]any{"web": map[string]any{"volumes": []any{
		map[string]any{"type": "bind", "source": entry, "target": "/data"}}}}}
	if code := side.entries(file); code != 0 {
		t.Fatalf("entries: exit %d", code)
	}
	calls, _ := os.ReadFile(acl)
	for _, p := range []string{filepath.Join(space, "mnt"), mnt, entry} {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		closed := fi.Mode().Perm()&0o070 == 0
		for _, line := range strings.Split(string(calls), "\n") {
			closed = closed || strings.Contains(line, "g::-") && strings.HasSuffix(line, " "+p)
		}
		if !closed {
			rel, _ := filepath.Rel(space, p)
			t.Errorf("%s stays open to the door's group: %v, setfacl calls:\n%s", rel, fi.Mode().Perm(), calls)
		}
	}
}
