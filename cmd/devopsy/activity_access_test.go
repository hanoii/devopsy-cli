package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// A --vars edit through a session writes its one line on the environment, or its level's for
// --vars-project, naming its keys and never a value; a read writes a read line, shown for get
// and list --show, a masked list and a shown one two keys of the counter, a get and a list
// --show one.
func TestActivityOfVars(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	last := func(args ...string) activity.Line {
		t.Helper()
		before := len(activityLines(t, host))
		out, code := s.run([]string{"LOG_LEVEL=s3cret-level"}, args...)
		ls := activityLines(t, host)[before:]
		if code != 0 || len(ls) == 0 {
			t.Fatalf("%v (%d): lines %+v\n%s", args, code, ls, out)
		}
		return ls[len(ls)-1]
	}
	if l := last("@prod", "--vars", "set", "LOG_LEVEL"); l.Kind != activity.KindVarsSet || l.Phase != activity.PhaseEnd || l.Result != activity.ResultOK || l.Env != "shop/prod" || strings.Join(l.Changed, " ") != "LOG_LEVEL" {
		t.Errorf("--vars set's line: %+v", l)
	}
	if l := last("@prod", "--vars", "set", "LOG_LEVEL"); len(l.Changed) != 0 || strings.Join(l.Same, " ") != "LOG_LEVEL" || l.Msg != "nothing changed: LOG_LEVEL left as it was" {
		t.Errorf("--vars set again's line: %+v", l)
	}
	if l := last("@prod", "--vars-project", "set", "LOG_LEVEL"); l.Kind != activity.KindVarsSet || l.Env != "shop/" {
		t.Errorf("--vars-project set's line: %+v", l)
	}
	for _, c := range []struct {
		args  []string
		shown bool
	}{{[]string{"--vars"}, false}, {[]string{"--vars", "get", "LOG_LEVEL"}, true}} {
		l := last(append([]string{"@prod"}, c.args...)...)
		if l.Kind != activity.KindRead || l.What != activity.ReadVars || l.Env != "shop/prod" || l.Shown != c.shown {
			t.Errorf("%v's read: %+v", c.args, l)
		}
	}
	before := len(activityLines(t, host))
	if out, code := s.run(nil, "@prod", "--vars", "list", "--show"); code != 0 || len(activityLines(t, host)) != before {
		t.Errorf("list --show after a get in the hour (%d): %+v\n%s", code, activityLines(t, host)[before:], out)
	}
	if l := last("@prod", "--vars", "unset", "LOG_LEVEL", "NO_KEY"); l.Kind != activity.KindVarsUnset || strings.Join(l.Changed, " ") != "LOG_LEVEL" || strings.Join(l.Same, " ") != "NO_KEY" {
		t.Errorf("--vars unset's line: %+v", l)
	}
	if strings.Contains(readString(host+activity.Path), "s3cret") {
		t.Error("a value in the log")
	}
}

// A key's line is derived on the server from the authorized_keys lines on the writer's stdin,
// one line each: its fingerprint as ssh-keygen -l prints it (a key in another form's too, by the
// fingerprint sshd logs), its comment cut to 100 bytes on a character's edge, restrict among its
// options, a project user's by its project and that project's id; no other option (a command=
// is a value). A line that holds no key, which a removal by its id drops, is named by that id,
// and a comment by nothing. A line of any length is read, as sshd reads one.
func TestActivityWriteKeyLines(t *testing.T) {
	t.Parallel()
	env, host := activityHost(t)
	home := strings.TrimPrefix(env[2], "DEVOPSY_HOME=")
	write(t, door.ProjectIDFileOf(filepath.Join(home, "door"), "shop"), "0123456789abcdef\n", 0o600)
	const blob = "AAAAC3NzaC1lZDI1NTE5AAAAIAT9Yfer/06vbL5hQlTJDcl3DQt7CM0AclRLnutAwbFK"
	long := strings.Repeat("é", 60)
	next, nextFP := ed25519Key(2)
	stdin := `command="/usr/bin/s3cret-cmd",restrict ssh-ed25519 ` + blob + " ci@runner\n# a comment\nnot a key\nssh-ed25519 " + blob + " " + long + "\n" +
		"ssh-ed25519 " + next + " " + strings.Repeat("x", 1<<20+1) + "\nssh-rsa " + rsaVariant(t, "rsa-sha2-512", 0) + " old\n"
	cmd := exec.Command(binary, remote.ActivityWriteFlag, "line", activity.KindSSHKeyRemoved, "--pid", "4242", "--result", activity.ResultOK, "--key-line", "--for", "shop")
	cmd.Env, cmd.Stdin = env, strings.NewReader(stdin)
	if out, err := cmd.CombinedOutput(); err != nil || len(out) != 0 {
		t.Fatalf("%v: %s", err, out)
	}
	ls := activityLines(t, host)
	if len(ls) != 5 {
		t.Fatalf("%d lines, want one a key and one the line that holds none: %+v", len(ls), ls)
	}
	if l := ls[4]; l.Key != "" || l.KeysLine != remote.LineID("not a key") || l.Msg != "line "+remote.LineID("not a key")+" removed for project shop's user" {
		t.Errorf("the line that holds no key, by its id: %+v", l)
	}
	if ls[2].Key != nextFP || ls[3].Key != blobFingerprint(testRSA) {
		t.Errorf("the key past a mebibyte's line, %s, and the key in another form, %s: %+v", nextFP, blobFingerprint(testRSA), ls[2:])
	}
	const fp = "SHA256:JWuX0MgiZiCsZO7biwqhd+oQ7GXmXXSevM9C2H+WxIE"
	if l := ls[0]; l.Kind != activity.KindSSHKeyRemoved || l.Phase != activity.PhaseEnd || l.Key != fp || l.Comment != "ci@runner" || !l.Restricted || l.For != "shop" || l.Project != "0123456789abcdef" || l.Env != "" || l.Pid != 4242 {
		t.Errorf("the restricted key's line: %+v", l)
	}
	if l := ls[1]; l.Key != fp || l.Restricted || l.Comment != strings.Repeat("é", 50) {
		t.Errorf("the long comment's line: %+v", l)
	}
	if raw := readString(filepath.Join(host, activity.Path)); strings.Contains(raw, "s3cret-cmd") || strings.Contains(raw, blob) {
		t.Errorf("an option's value or the key itself in the log:\n%s", raw)
	}
	for _, args := range [][]string{{"line", activity.KindSSHKeyAdded, "--result", activity.ResultOK}, {"line", activity.KindVarsSet, "--result", activity.ResultOK, "--key-line"}} {
		if out, code := activityWrite(t, env, args...); code != 2 {
			t.Errorf("%v (%d): %s", args, code, out)
		}
	}
}

// A key's line in the activity log names the key sshd lets in with it, read as sshd reads its
// options (a quoted value's \" part of it): a line whose option quotes another key's words is
// logged by its own key's fingerprint and comment, never the quoted key's, and no option's value
// reaches the log.
func TestActivityKeyLineNamesTheKeySSHDReads(t *testing.T) {
	t.Parallel()
	env, host := activityHost(t)
	real, realFP := ed25519Key(1)
	decoy, decoyFP := ed25519Key(2)
	line := `environment="NOTE=\" ssh-ed25519 ` + decoy + ` \" token=s3cret-value" ssh-ed25519 ` + real + ` ci@runner`
	// What sshd reads of the line, by ssh-keygen where there is one: it skips a line's options
	// as sshd does.
	if keygen, err := exec.LookPath("ssh-keygen"); err == nil {
		f := filepath.Join(t.TempDir(), "authorized_keys")
		write(t, f, line+"\n", 0o600)
		out, err := exec.Command(keygen, "-lf", f).CombinedOutput()
		if err != nil || !strings.Contains(string(out), realFP) || strings.Contains(string(out), decoyFP) {
			t.Fatalf("ssh-keygen reads another key of the line (%v): %s", err, out)
		}
	}
	cmd := exec.Command(binary, remote.ActivityWriteFlag, "line", activity.KindSSHKeyAdded, "--pid", "4242", "--result", activity.ResultOK, "--key-line")
	cmd.Env, cmd.Stdin = env, strings.NewReader(line+"\n")
	if out, err := cmd.CombinedOutput(); err != nil || len(out) != 0 {
		t.Fatalf("%v: %s", err, out)
	}
	ls := activityLines(t, host)
	if len(ls) != 1 || ls[0].Key != realFP || ls[0].Comment != "ci@runner" {
		t.Errorf("the line of the key sshd lets in, %s (ci@runner): %+v", realFP, ls)
	}
	if strings.Contains(readString(filepath.Join(host, activity.Path)), "s3cret-value") {
		t.Error("an option's value in the log")
	}
}

// A project user's end is a note once it went through (project-user-ended), by its project,
// whoever asked it, its pid the script's that ran it, and once its processes ended whatever
// fails after; none for an end that failed. The user is no Unix user here: its end
// has no process to end, and goes through.
func TestActivityOfAProjectUsersEnd(t *testing.T) {
	t.Parallel()
	env, host := activityHost(t)
	end := func() (int, string) {
		t.Helper()
		cmd := exec.Command(binary, remote.EndProjectUserFlag, "devopsy-shop")
		cmd.Env = env
		out, _ := cmd.CombinedOutput()
		return cmd.ProcessState.ExitCode(), string(out)
	}
	if code, out := end(); code != 0 {
		t.Fatalf("the end: exit %d\n%s", code, out)
	}
	ls := activityLines(t, host)
	// Its pid the script's that ran it (here the test), whose key's line it hangs under.
	if len(ls) != 1 || ls[0].Kind != activity.KindProjectUserEnded || ls[0].Phase != activity.PhaseNote || ls[0].For != "shop" || ls[0].Env != "" || ls[0].Pid != os.Getpid() {
		t.Fatalf("the end's note: %+v", ls)
	}
	// Its keys' renewal failing after its processes ended (the keys a directory): the end
	// fails, and its note is written.
	home := strings.TrimPrefix(env[2], "DEVOPSY_HOME=")
	keys := filepath.Join(home, "door", "keys", "devopsy-shop")
	if err := os.MkdirAll(keys, 0o700); err != nil {
		t.Fatal(err)
	}
	if code, out := end(); code == 0 || len(activityLines(t, host)) != 2 {
		t.Errorf("an end whose renewal failed (%d): %+v\n%s", code, activityLines(t, host), out)
	}
	// The door's directory a file: the sync keys' lock not taken, the end fails, no note.
	if err := os.RemoveAll(filepath.Join(home, "door")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(home, "door"), "", 0o600)
	if code, out := end(); code == 0 || len(activityLines(t, host)) != 2 {
		t.Errorf("an end that failed (%d): %+v\n%s", code, activityLines(t, host), out)
	}
}

// A wait in Go on a named lock that its bound ended is a lock-gave-up note, written before it
// says anything: the lock, the wait's words, what asked and the environment of the release it
// runs in. What asked is the script's it runs in (remote.AskedEnv), else devopsy's own flag it
// runs with, never a flag it passes to compose, nor a hidden flag no script ran. None for a wait
// with no lock named, none for one its context ended (an interrupt). A script's note through
// the writer keeps a lock by its name alone and what asked only where it reads as a kind, a
// flag or a verb.
func TestGoWaitGaveUpNote(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	code := filepath.Join(s.root, "shop", "prod", "releases", "1", "code")
	if err := os.MkdirAll(filepath.Join(code, ".devopsy"), 0o755); err != nil {
		t.Fatal(err)
	}
	waitAs := func(args []string, lock string, env ...string) {
		t.Helper()
		// The test binary, whose TestMain runs the wait as devopsy run with args would.
		cmd := exec.Command(os.Args[0], args...)
		cmd.Dir, cmd.Env = code, append(append(slices.Clone(s.env), "DEVOPSY_TEST_GAVE_UP="+lock), env...)
		out, _ := cmd.CombinedOutput()
		if cmd.ProcessState.ExitCode() != 1 {
			t.Fatalf("%s: exit %d\n%s", lock, cmd.ProcessState.ExitCode(), out)
		}
	}
	images := []string{"--images", "prune"}
	waitAs(images, activity.LockImages, remote.AskedEnv+"="+activity.KindRelease)
	ls := activityLines(t, host)
	if len(ls) != 1 || ls[0].Kind != activity.KindLockGaveUp || ls[0].Phase != activity.PhaseNote || ls[0].Lock != activity.LockImages ||
		ls[0].Held != "another edit" || ls[0].Asked != activity.KindRelease || ls[0].Env != "shop/prod" {
		t.Fatalf("the note: %+v", ls)
	}
	for args, want := range map[string]string{"--releases": "--releases", "@prod --snapshots": "--snapshots", "--profile ci up": "", "--images prune": ""} {
		waitAs(strings.Fields(args), activity.LockUIDs)
		ls := activityLines(t, host)
		if l := ls[len(ls)-1]; l.Kind != activity.KindLockGaveUp || l.Lock != activity.LockUIDs || l.Asked != want {
			t.Errorf("%s: asked %q, want %q", args, l.Asked, want)
		}
	}
	// A wait whose site knows its environment (a destroy's free of its claims) notes it on that
	// one, wherever devopsy runs.
	waitAs(images, activity.LockUIDs, "DEVOPSY_TEST_GAVE_UP_ON=shop/eu/qa")
	if ls := activityLines(t, host); ls[len(ls)-1].Env != "shop/eu/qa" {
		t.Errorf("the env of a wait that knows it: %+v", ls[len(ls)-1])
	}
	waitAs(images, activity.LockUIDs, "DEVOPSY_TEST_GAVE_UP_ON=shop//qa")
	if ls := activityLines(t, host); ls[len(ls)-1].Env != "shop/qa" {
		t.Errorf("the env of a wait that knows it, no instance: %+v", ls[len(ls)-1])
	}
	waitAs(images, "-")
	waitAs(images, activity.LockImages, "DEVOPSY_TEST_GAVE_UP_CANCEL=1")
	if ls := activityLines(t, host); len(ls) != 7 {
		t.Errorf("a wait with no lock named, or interrupted, wrote: %+v", ls[7:])
	}
	// A script's, through the writer: a lock by its name alone, what asked only as a word.
	if out, code := activityWrite(t, s.env, "note", activity.KindLockGaveUp, "--lock", "mine"); code != 2 {
		t.Errorf("a lock that is none (%d): %s", code, out)
	}
	if out, code := activityWrite(t, s.env, "note", activity.KindLockGaveUp, "--lock", activity.LockRelease, "--asked", "--vars set S3CRET=x", "--env", "shop/prod"); code != 0 {
		t.Errorf("%d: %s", code, out)
	}
	if ls := activityLines(t, host); len(ls) != 8 || ls[7].Lock != activity.LockRelease || ls[7].Asked != "" || ls[7].Env != "shop/prod" {
		t.Errorf("the writer's note: %+v", ls[7:])
	}
}

// A --vars edit's line keeps what it changed in its words: the names it left as they were (a
// whole .env set again) are capped and counted as those it changed are, so a set that changed
// two keys of 120 still says which.
func TestActivityVarsLineKeepsWhatChanged(t *testing.T) {
	t.Parallel()
	env, host := activityHost(t)
	var same []string
	for i := range 120 {
		same = append(same, fmt.Sprintf("APP_SETTING_NUMBER_%03d", i))
	}
	if out, code := activityWrite(t, env, "line", activity.KindVarsSet, "--env", "shop/prod", "--pid", "42", "--result", activity.ResultOK, "--exit", "0",
		"--changed", "DB_URL API_KEY", "--same", strings.Join(same, " ")); code != 0 {
		t.Fatalf("%d: %s", code, out)
	}
	ls := activityLines(t, host)
	if len(ls) != 1 || strings.Join(ls[0].Changed, " ") != "DB_URL API_KEY" || !strings.Contains(ls[0].Msg, "DB_URL") || len(ls[0].Same) != activity.MaxList || ls[0].SameMore != 100 || !strings.Contains(ls[0].Msg, " and 100 more left as it was") {
		t.Errorf("the line of a set that changed DB_URL and API_KEY: changed %q, more %d, %d same, words %q", ls[0].Changed, ls[0].More, len(ls[0].Same), ls[0].Msg)
	}
}

// What asked a wait in Go is the innermost operation open where it is given up: an operation
// opened inside another is read until its end gives the outer one back, and with none open, the
// script's it runs in.
//
// Not parallel: it opens operations, which set package-level variables (openKinds, opStopper),
// and sets remote.AskedEnv.
func TestGoAskedTheOpenOperation(t *testing.T) {
	t.Setenv(remote.AskedEnv, activity.KindRelease)
	defer func(s string) { opStopper = s }(opStopper)
	outer := startOp(t.TempDir(), t.TempDir(), activity.KindSync, nil)
	inner := startOp(t.TempDir(), t.TempDir(), activity.KindImport, nil)
	if got := goAsked(); got != activity.KindImport {
		t.Errorf("inside both: %q", got)
	}
	inner.ok()
	if got := goAsked(); got != activity.KindSync {
		t.Errorf("the inner one ended: %q", got)
	}
	inner.ok()
	outer.ok()
	if got := goAsked(); got != activity.KindRelease {
		t.Errorf("both ended: %q", got)
	}
}
