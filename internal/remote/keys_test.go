package remote

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/setup"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

func TestAuthorizedKeys(t *testing.T) {
	t.Parallel()
	const key = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIEuaxIKUCdcH/5b0njntAmDSby4e2SdCbfB+x/kDNl8g sample@test"
	const fp = "SHA256:n/tqoqzvcpkAa4l/m4VLZA4qrzyW77jYa7MCEQpfF/Q"
	k, err := ParseAuthorizedKey(key)
	if err != nil || k.Options != "" || k.Type != "ssh-ed25519" || k.Comment != "sample@test" || k.Line() != key {
		t.Fatalf("plain: %+v %v", k, err)
	}
	if got, _ := k.Fingerprint(); got != fp {
		t.Errorf("fingerprint %s, want %s (ssh-keygen -lf)", got, fp)
	}
	// Options, one quoting a space; the comment may have spaces too.
	k, err = ParseAuthorizedKey(`restrict,command="echo hi there",agent-forwarding ` + key + " more words")
	if err != nil || k.Options != `restrict,command="echo hi there",agent-forwarding` || k.Comment != "sample@test more words" || k.Blob != "AAAAC3NzaC1lZDI1NTE5AAAAIEuaxIKUCdcH/5b0njntAmDSby4e2SdCbfB+x/kDNl8g" {
		t.Errorf("options: %+v %v", k, err)
	}
	for _, bad := range []string{"not a key", "ssh-ed25519", "ssh-ed25519 ***", "-----BEGIN OPENSSH PRIVATE KEY-----"} {
		if k, err := ParseAuthorizedKey(bad); err == nil {
			t.Errorf("%q parsed: %+v", bad, k)
		}
	}
	if k, err := ParseAuthorizedKey("# a comment"); err != nil || k != nil {
		t.Errorf("comment line: %+v %v", k, err)
	}
	// A line neither blank, a comment nor a key as ssh-keygen writes it is odd, by its number
	// and the id of its bytes, a blank one of CRLF's included in none; a key sshd reads in
	// another form is odd with that key, under the fingerprint sshd logs.
	renamed := testReblob(t, testRSA, "rsa-sha2-512", 0)
	keys, odd := ParseAuthorizedKeys("# head\n\n" + key + "\nbroken line\n" + RestrictedKeyOptions + " " + key + "\n\r\nssh-rsa " + renamed + " old\n")
	rsaFP, _ := AuthorizedKey{Blob: testRSA}.Fingerprint()
	if len(keys) != 2 || keys[1].Options != RestrictedKeyOptions || len(odd) != 2 || odd[0] != (OddLine{N: 4, ID: LineID("broken line")}) || odd[1].N != 7 || odd[1].Key == nil || odd[1].Key.Blob != renamed {
		t.Fatalf("file: %+v, odd %+v", keys, odd)
	}
	if fp, _ := odd[1].Key.Fingerprint(); fp != rsaFP || odd[1].Key.Standard() || !keys[0].Standard() {
		t.Errorf("a key in another form: %s, standard %v; want %s", fp, odd[1].Key.Standard(), rsaFP)
	}
}

// removeInput is KeysRemoveScript's stdin for blob from the keys in content, as the operator's
// devopsy sends it (KeysRemoveInput): the blob, then the ways in it read (WaysIn).
func removeInput(content, blob string) string {
	keys, _ := ParseAuthorizedKeys(content)
	return KeysRemoveInput([]AuthorizedKey{{Blob: blob}}, WaysIn(keys, ClockAt(time.Now())))
}

// A commented-out key is no key: removing the last real one is refused.
func TestKeysRemoveLast(t *testing.T) {
	t.Parallel()
	home, bin := t.TempDir(), t.TempDir()
	write(t, filepath.Join(bin, "flock"), "#!/bin/sh\nexit 0\n")
	if err := os.Chmod(filepath.Join(bin, "flock"), 0o755); err != nil {
		t.Fatal(err)
	}
	keys := filepath.Join(home, ".ssh", "authorized_keys")
	removeAsked := func(in string) int {
		cmd := exec.Command("sh", "-c", proofHead(true)+KeysRemoveScript("", ""))
		cmd.Env = []string{"HOME=" + home, "PATH=" + bin + ":/usr/bin:/bin"}
		cmd.Stdin = strings.NewReader(in)
		_ = cmd.Run()
		return cmd.ProcessState.ExitCode()
	}
	remove := func(blob string) int { return removeAsked(removeInput(readFile(keys), blob)) }
	write(t, keys, "ssh-ed25519 "+testEd+" laptop\n# ssh-ed25519 AAAAold retired\n")
	if code := remove(testEd); code != 1 || !strings.Contains(readFile(keys), testEd) {
		t.Errorf("last key beside a comment: exit %d, file %q", code, readFile(keys))
	}
	// A sync's key is no one's way in: it only does that sync's requests.
	write(t, keys, "ssh-ed25519 "+testEd+" laptop\nrestrict,command=\"devopsy --sync-child 1.0a1b2c /srv/x vm2:x\" ssh-ed25519 "+testEd2+" devopsy-sync-1.0a1b2c\n")
	if code := remove(testEd); code != 1 || !strings.Contains(readFile(keys), testEd) {
		t.Errorf("last key beside a sync's: exit %d, file %q", code, readFile(keys))
	}
	// A line naming a type with a word after it that is no key's blob is none (a key cut short).
	write(t, keys, "ssh-ed25519 "+testEd+" laptop\nssh-ed25519 AAAAtwo ci\n")
	if code := remove(testEd); code != 1 {
		t.Errorf("last key beside a key cut short: exit %d, file %q", code, readFile(keys))
	}
	write(t, keys, "ssh-ed25519 "+testEd+" laptop\nssh-ed25519 "+testEd2+" ci\n")
	// The ways in cut short, by a session that dropped while sending them, never read as fewer:
	// the removal is refused, nothing changed.
	for _, cut := range []string{removeInput(readFile(keys), testEd)[:len(testEd)+1+len(testEd)/2], testEd + "\n", testEd} {
		if code := removeAsked(cut); code != 1 || readFile(keys) != "ssh-ed25519 "+testEd+" laptop\nssh-ed25519 "+testEd2+" ci\n" {
			t.Errorf("the ways cut short (%q): exit %d, file %q", cut, code, readFile(keys))
		}
	}
	if code := remove(testEd); code != 0 || strings.Contains(readFile(keys), testEd) {
		t.Errorf("one of two keys: exit %d, file %q", code, readFile(keys))
	}
}

// An expiry-time is judged by the server's clock, where the script acts: an add of a key whose
// expiry-time passed is refused, and a way in the operator read that expired since is none to
// the last key's guard, in the server's zone or in UTC alike.
func TestKeysExpiryByTheServersClock(t *testing.T) {
	t.Parallel()
	home, bin := t.TempDir(), t.TempDir()
	write(t, filepath.Join(bin, "flock"), "#!/bin/sh\nexit 0\n")
	if err := os.Chmod(filepath.Join(bin, "flock"), 0o755); err != nil {
		t.Fatal(err)
	}
	keys := filepath.Join(home, ".ssh", "authorized_keys")
	run := func(script, in string) int {
		cmd := exec.Command("sh", "-c", proofHead(true)+script)
		cmd.Env = []string{"HOME=" + home, "PATH=" + bin + ":/usr/bin:/bin"}
		cmd.Stdin = strings.NewReader(in)
		_ = cmd.Run()
		return cmd.ProcessState.ExitCode()
	}
	write(t, keys, "ssh-ed25519 "+testEd+" admin\n")
	for _, gone := range []string{"20200101", "20200101000000Z", "202001011200utc"} {
		line := `expiry-time="` + gone + `" ssh-ed25519 ` + testEd2 + " ci"
		if code := run(KeysAddScript("", ""), addInput(line)); code != 1 || strings.Contains(readFile(keys), testEd2) {
			t.Errorf("%s: a key that expired added (%d): %q", gone, code, readFile(keys))
		}
	}
	line := `expiry-time="20991231" ssh-ed25519 ` + testEd2 + " ci"
	if code := run(KeysAddScript("", ""), addInput(line)); code != 0 || !strings.Contains(readFile(keys), testEd2) {
		t.Fatalf("a key that has not expired (%d): %q", code, readFile(keys))
	}
	// The operator read the CI key as a way in; by the server's clock it expired since.
	ci, _ := ParseAuthorizedKey(line)
	ci.Options = `expiry-time="20200101"`
	if code := run(KeysRemoveScript("", ""), KeysRemoveInput([]AuthorizedKey{{Blob: testEd}}, []AuthorizedKey{{Blob: testEd}, *ci})); code != 1 || !strings.Contains(readFile(keys), testEd+" admin") {
		t.Errorf("the last way in removed beside a key that expired (%d): %q", code, readFile(keys))
	}
	ci.Options = `expiry-time="20991231Z"`
	if code := run(KeysRemoveScript("", ""), KeysRemoveInput([]AuthorizedKey{{Blob: testEd}}, []AuthorizedKey{{Blob: testEd}, *ci})); code != 0 || strings.Contains(readFile(keys), testEd+" admin") {
		t.Errorf("a way in removed beside another (%d): %q", code, readFile(keys))
	}
}

// The ways in reach the guard through a file, never an argument, which Linux bounds at 128 KiB
// (MAX_ARG_STRLEN): with more than fit (some 180 RSA keys of 4096 bits), a way in's removal
// among the others goes through.
func TestKeysRemoveAmongManyWaysIn(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	keys := filepath.Join(home, ".ssh", "authorized_keys")
	var content strings.Builder
	var first string
	for i := range 200 {
		// An RSA key of 4096 bits as ssh-keygen writes it: e 65537, n with its first bit set.
		var n []byte
		for j := 0; len(n) < 512; j++ {
			sum := sha256.Sum256([]byte(strconv.Itoa(i) + "." + strconv.Itoa(j)))
			n = append(n, sum[:]...)
		}
		n[0] |= 0x80
		blob := base64.StdEncoding.EncodeToString(mpint(mpint(sshString(nil, []byte("ssh-rsa")), []byte{1, 0, 1}), n))
		if k := (AuthorizedKey{Type: "ssh-rsa", Blob: blob}); !k.Standard() || !k.LetsIn() {
			t.Fatalf("key %d is no way in as devopsy reads it", i)
		}
		if i == 0 {
			first = blob
		}
		content.WriteString("ssh-rsa " + blob + " key" + strconv.Itoa(i) + "\n")
	}
	write(t, keys, content.String())
	if code := removeKey(t, home, first); code != 0 || strings.Contains(readFile(keys), first) {
		t.Errorf("one way in of 200 removed: exit %d, the key still there %v; want it gone, 199 ways in being left", code, strings.Contains(readFile(keys), first))
	}
}

// Removing any of a project user's keys ends the user once the key is gone, as --project-users
// remove does (devopsy's EndProjectUserFlag: its processes, its linger, then its sync keys): a
// key removed is one no longer trusted, and what it may have left running (nohup, setsid)
// would outlive it and keep calling the door by its group. The deploy user's own keys never
// end anything. An end that fails fails the removal: the key is gone, and the operator must
// know what runs.
func TestKeysRemoveEndsTheUsersProcesses(t *testing.T) {
	t.Parallel()
	home, bin := t.TempDir(), t.TempDir()
	calls := filepath.Join(bin, "calls")
	for name, body := range map[string]string{
		"flock":   "exit 0",
		"id":      `case "$1" in -nG) echo devopsy ;; -u) [ "$2" = devopsy-shop ] && echo 10002 || /usr/bin/id -u ;; *) exit 1 ;; esac`,
		"devopsy": `echo "devopsy $*" >>` + calls + `; [ ! -e ` + filepath.Join(bin, "fails") + ` ]`,
	} {
		if err := testfile.Write(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	keys := filepath.Join(home, "door", "keys", "devopsy-shop")
	remove := func(user, blob string) (int, string) {
		t.Helper()
		os.Remove(calls)
		cmd := exec.Command("sh", "-c", proofHead(true)+KeysRemoveScript(user, ""))
		cmd.Env = []string{"HOME=" + home, "DEVOPSY_HOME=" + filepath.Join(home), "PATH=" + bin + ":/usr/bin:/bin"}
		cmd.Stdin = strings.NewReader(blob + "\n\n")
		out, _ := cmd.CombinedOutput()
		got, _ := os.ReadFile(calls)
		return cmd.ProcessState.ExitCode(), string(out) + string(got)
	}
	ended := func(out string) bool { return strings.Contains(out, "devopsy "+EndProjectUserFlag+" devopsy-shop\n") }
	write(t, keys, "ssh-ed25519 "+testEd+" laptop\nssh-ed25519 "+testEd2+" ci\n")
	if code, out := remove("devopsy-shop", testEd); code != 0 || !ended(out) {
		t.Errorf("one of two keys (%d) leaves the user:\n%s", code, out)
	}
	if code, out := remove("devopsy-shop", testEd2); code != 0 || !ended(out) {
		t.Errorf("its last key (%d) leaves the user:\n%s", code, out)
	}
	write(t, filepath.Join(bin, "fails"), "")
	write(t, keys, "ssh-ed25519 "+testEd2+" ci\n")
	if code, out := remove("devopsy-shop", testEd2); code == 0 || !ended(out) || readFile(keys) != "" {
		t.Errorf("an end that failed (%d) passes, or keeps the key:\n%s", code, out)
	}
	os.Remove(filepath.Join(bin, "fails"))
	write(t, filepath.Join(home, ".ssh", "authorized_keys"), "ssh-ed25519 "+testEd+" laptop\nssh-ed25519 "+testEd2+" ci\n")
	if code, out := remove("", testEd); code != 0 || strings.Contains(out, EndProjectUserFlag) {
		t.Errorf("the deploy user's key (%d) ends a user:\n%s", code, out)
	}
}

// A key's edit writes its lines once the file is in place (act_try activity-access, the
// features read by act_try itself, the scripts having no prelude): an add the line it added, a
// removal each line it dropped, on the writer's stdin, a project user's with its project; its
// refusals none. A server whose devopsy lacks the feature, or has no devopsy at all, edits the
// same with no line.
func TestKeysLines(t *testing.T) {
	t.Parallel()
	home, bin := t.TempDir(), t.TempDir()
	calls := filepath.Join(bin, "calls")
	const one, two = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAT9Yfer/06vbL5hQlTJDcl3DQt7CM0AclRLnutAwbFK", "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIPkVz0SeYpQpDNG2uM1BtNSy2LkZ2w3gYBGsgWAIEtxd"
	for name, body := range map[string]string{
		"flock": `exit "${FAKE_FLOCK:-0}"`,
		"id":    `case "$1" in -nG) echo devopsy ;; -u) [ "$2" = devopsy-shop ] && echo 10002 || /usr/bin/id -u ;; *) exit 1 ;; esac`,
		"devopsy": `case "$1" in
  --release-settings) echo "features=${FAKE_FEATURES:-}" ;;
  ` + ActivityWriteFlag + `) shift; { echo "$*"; cat; } >>` + calls + ` ;;
esac`,
	} {
		if err := testfile.Write(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	run := func(script, stdin string, env ...string) (int, string) {
		t.Helper()
		os.Remove(calls)
		cmd := exec.Command("sh", "-c", proofHead(true)+script)
		cmd.Env = append([]string{"HOME=" + home, "DEVOPSY_HOME=" + home, "PATH=" + bin + ":/usr/bin:/bin", "FAKE_FEATURES=a " + ActivityAccessFeature}, env...)
		cmd.Stdin = strings.NewReader(stdin)
		out, _ := cmd.CombinedOutput()
		if c := cmd.ProcessState.ExitCode(); c > 1 && c != LockGaveUpExit && c != 130 {
			t.Errorf("exit %d:\n%s", cmd.ProcessState.ExitCode(), out)
		}
		return cmd.ProcessState.ExitCode(), readFile(calls)
	}
	deploy := filepath.Join(home, ".ssh", "authorized_keys")
	write(t, deploy, two+" laptop\n")
	// Its lock given up: a note before its error, exit 75; none for a wait a signal ended, 130.
	if code, got := run(KeysAddScript("", ""), addInput(one+" ci"), "FAKE_FLOCK=1"); code != LockGaveUpExit || !regexp.MustCompile("^note "+activity.KindLockGaveUp+" --lock keys --held another edit of "+regexp.QuoteMeta(deploy)+" --asked --ssh-keys --pid [0-9]+\n$").MatchString(got) {
		t.Errorf("its lock given up (%d): %q", code, got)
	}
	// A project user's keys by that user, as Go's wait on them names them (KeysHeld).
	if code, got := run(KeysAddScript("devopsy-shop", ""), addInput(one+" ci"), "FAKE_FLOCK=1"); code != LockGaveUpExit || !strings.Contains(got, " --held "+KeysHeld(UserKeysName("devopsy-shop"))+" --asked ") {
		t.Errorf("a project user's lock given up (%d): %q", code, got)
	}
	if code, got := run(KeysAddScript("", ""), addInput(one+" ci"), "FAKE_FLOCK=130"); code != 130 || got != "" {
		t.Errorf("its wait a signal ended (%d): %q", code, got)
	}
	if code, got := run(KeysAddScript("", ""), addInput("restrict "+one+" ci")); code != 0 || !keyCall(got, activity.KindSSHKeyAdded, "", "restrict "+one+" ci\n") {
		t.Errorf("an add (%d): %q", code, got)
	}
	if code, got := run(KeysAddScript("", ""), addInput(one+" again")); code != 1 || got != "" {
		t.Errorf("an add refused (%d): %q", code, got)
	}
	// The same key twice: both lines go, a line each.
	write(t, deploy, two+" laptop\n"+one+" ci\n"+one+" ci-old\n")
	if code, got := run(KeysRemoveScript("", ""), removeInput(readFile(deploy), strings.Fields(one)[1])); code != 0 || !keyCall(got, activity.KindSSHKeyRemoved, "", one+" ci\n"+one+" ci-old\n") {
		t.Errorf("a removal (%d): %q", code, got)
	}
	if code, got := run(KeysRemoveScript("", ""), removeInput(readFile(deploy), strings.Fields(two)[1])); code != 1 || got != "" || readFile(deploy) != two+" laptop\n" {
		t.Errorf("the last key's removal refused (%d): %q", code, got)
	}
	keys := filepath.Join(home, "door", "keys", "devopsy-shop")
	write(t, keys, two+" laptop\n")
	if code, got := run(KeysAddScript("devopsy-shop", ""), addInput(one+" ci")); code != 0 || !keyCall(got, activity.KindSSHKeyAdded, "shop", one+" ci\n") {
		t.Errorf("a project user's add (%d): %q", code, got)
	}
	// Without the feature, or with no devopsy on the server: the edit, no line.
	if code, got := run(KeysRemoveScript("devopsy-shop", ""), strings.Fields(one)[1]+"\n\n", "FAKE_FEATURES=a b"); code != 0 || got != "" || strings.Contains(readFile(keys), "ci") {
		t.Errorf("a removal on a server without the feature (%d): %q", code, got)
	}
	write(t, deploy, two+" laptop\n")
	// Its fakes but devopsy: macOS has no flock of its own.
	bare := t.TempDir()
	for _, f := range []string{"flock", "id"} {
		if err := os.Link(filepath.Join(bin, f), filepath.Join(bare, f)); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("sh", "-c", proofHead(true)+KeysAddScript("", ""))
	cmd.Env = []string{"HOME=" + home, "PATH=" + bare + ":/usr/bin:/bin"}
	cmd.Stdin = strings.NewReader(addInput(one + " ci"))
	if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(readFile(deploy), "ci") {
		t.Errorf("an add on a server with no devopsy (%v):\n%s", err, out)
	}
}

// Keys of each kind keyTypes names, public, for the tests of a key's line: an ed25519 key and
// another, an RSA key, an ECDSA one on nistp256, a security key's ECDSA key (the curve's base
// point, for the application ssh:), and an ed25519 and an RSA certificate.
const (
	testEd     = "AAAAC3NzaC1lZDI1NTE5AAAAIAT9Yfer/06vbL5hQlTJDcl3DQt7CM0AclRLnutAwbFK"
	testEd2    = "AAAAC3NzaC1lZDI1NTE5AAAAIPkVz0SeYpQpDNG2uM1BtNSy2LkZ2w3gYBGsgWAIEtxd"
	testRSA    = "AAAAB3NzaC1yc2EAAAADAQABAAABAQCs89Jm6IOz6JoCxd/VvZYzLwUBoTJZeBxb8c5pR2FbSw8FYs0+rBYFovX62PopK7Vud+bW9Q93tqxM5nWaF/t4fVQzRcEhhWy7WWQtb0jnvEhLrnAx7Wx8OwmEVboCQSzF4tHV2P67jEi6DdFYpNJBhh7dknpKOBMueZo/g2WQYy75DettK1YRlZW7wOeoJzQttxZLO9wm1pRvhsNvZVwsiSPF0shETGCyTO+fd4ZYRLO4lTScfhyBaSq6UFHQv6wdJk6T5XT8xnoZlM0VVKv9yM6PpN1sSGXHjkucKJbYq/VaxvJaZDSKRhvLfH4UWE+LdzIFOOSm37T/vBkOlIZV"
	testEC     = "AAAAE2VjZHNhLXNoYTItbmlzdHAyNTYAAAAIbmlzdHAyNTYAAABBBJ8FR5tdmjxsLpkA4Fi073KWesUpN36Dmxwyo8C6/mhg6tYQLi1VS49HCTFndXpn6lIWP2Eeb9ITStAMfVH8pVM="
	testSK     = "AAAAInNrLWVjZHNhLXNoYTItbmlzdHAyNTZAb3BlbnNzaC5jb20AAAAIbmlzdHAyNTYAAABBBGsX0fLhLEJH+Lzm5WOkQPJ3A32BLeszoPShOUXYmMKWT+NC4v4af5uO5+tKfA+eFivOM1drMV7Oy7ZAaDe/UfUAAAAEc3NoOg=="
	testEdCrt  = "AAAAIHNzaC1lZDI1NTE5LWNlcnQtdjAxQG9wZW5zc2guY29tAAAAIJKD2xxmfkL79CO+0LEGe691fQBTzYmVaT+PIktRSIdXAAAAIAT9Yfer/06vbL5hQlTJDcl3DQt7CM0AclRLnutAwbFKAAAAAAAAAAAAAAABAAAAAWMAAAAFAAAAAXUAAAAAaVXjMAAAAABpVzSwAAAAAAAAAIIAAAAVcGVybWl0LVgxMS1mb3J3YXJkaW5nAAAAAAAAABdwZXJtaXQtYWdlbnQtZm9yd2FyZGluZwAAAAAAAAAWcGVybWl0LXBvcnQtZm9yd2FyZGluZwAAAAAAAAAKcGVybWl0LXB0eQAAAAAAAAAOcGVybWl0LXVzZXItcmMAAAAAAAAAAAAAADMAAAALc3NoLWVkMjU1MTkAAAAgro6GT6WvfLR7ZJYJyCX4+73izmuz90wMarfXVyn0z4QAAABTAAAAC3NzaC1lZDI1NTE5AAAAQB6/5MHA77wpcB/35uBvKdiv3UuZjhhqPR1FbV9DcGS+/cldR01CUiuzF8SH4BIpybg4RaniQIWiWC+RFbilCQY="
	testRSACrt = "AAAAHHNzaC1yc2EtY2VydC12MDFAb3BlbnNzaC5jb20AAAAgKctGceqTff27YmKERIme0YAC4aSsG5scY04cZJ3lhV0AAAADAQABAAABAQCs89Jm6IOz6JoCxd/VvZYzLwUBoTJZeBxb8c5pR2FbSw8FYs0+rBYFovX62PopK7Vud+bW9Q93tqxM5nWaF/t4fVQzRcEhhWy7WWQtb0jnvEhLrnAx7Wx8OwmEVboCQSzF4tHV2P67jEi6DdFYpNJBhh7dknpKOBMueZo/g2WQYy75DettK1YRlZW7wOeoJzQttxZLO9wm1pRvhsNvZVwsiSPF0shETGCyTO+fd4ZYRLO4lTScfhyBaSq6UFHQv6wdJk6T5XT8xnoZlM0VVKv9yM6PpN1sSGXHjkucKJbYq/VaxvJaZDSKRhvLfH4UWE+LdzIFOOSm37T/vBkOlIZVAAAAAAAAAAAAAAABAAAAAWMAAAAFAAAAAXUAAAAAaVXjMAAAAABpVzSwAAAAAAAAAIIAAAAVcGVybWl0LVgxMS1mb3J3YXJkaW5nAAAAAAAAABdwZXJtaXQtYWdlbnQtZm9yd2FyZGluZwAAAAAAAAAWcGVybWl0LXBvcnQtZm9yd2FyZGluZwAAAAAAAAAKcGVybWl0LXB0eQAAAAAAAAAOcGVybWl0LXVzZXItcmMAAAAAAAAAAAAAADMAAAALc3NoLWVkMjU1MTkAAAAgro6GT6WvfLR7ZJYJyCX4+73izmuz90wMarfXVyn0z4QAAABTAAAAC3NzaC1lZDI1NTE5AAAAQGPAYoFCdm8+fnkhiGMhFnlYQb3EnrI6SyBlmUuAya0sp8AGIjVbP+q56pPSQSO8d4+QHr375/K5v7dTE1qocgw="
)

// A key's line is read one way by the operator's devopsy (ParseAuthorizedKey), by the keys'
// scripts (keyBlobAwk) and by sshd (sshkey_read, ssh-keygen -lf's too, the oracle where there
// is one): a type by sshd's names (keyTypes), the signature's and WebAuthn's included, of the
// kind its blob names; the blob up to a space or tab, what b64_pton skips in it skipped (a CR
// at a CRLF line's end, a vertical tab, a form feed), strict base64; else the key after the
// options, a quote opening and closing a value and \" skipped whole, so an option quoting
// another key's words is part of the options. The removal finds each key sshd reads by the
// blob read so.
func TestKeyBlobOneReading(t *testing.T) {
	t.Parallel()
	keygen, _ := exec.LookPath("ssh-keygen")
	for line, want := range map[string]string{
		"ssh-ed25519 " + testEd + " a":                            testEd,
		"  \tssh-ed25519\t" + testEd:                              testEd,
		"restrict,command=\"x y\" ssh-ed25519 " + testEd + " a b": testEd,
		`environment="NOTE=\" ssh-ed25519 ` + testEd2 + ` \" t=v" ssh-ed25519 ` + testEd + ` ci@runner`: testEd,
		`command="echo \\" ssh-ed25519 ` + testEd2 + ` " ssh-ed25519 ` + testEd:                         testEd,
		`environment="A=" ssh-ed25519 ` + testEd2:                                                       testEd2,
		`a\"b ssh-ed25519 ` + testEd + " ci":                                                            testEd,
		"ssh-ed25519 ssh-ed25519 " + testEd + " ci":                                                     testEd,
		"rsa-sha2-512 " + testRSA + " ci":                                                               testRSA,
		"restrict rsa-sha2-256 " + testRSA + " ci":                                                      testRSA,
		"ecdsa-sha2-nistp256 " + testEC + " ci":                                                         testEC,
		"webauthn-sk-ecdsa-sha2-nistp256@openssh.com " + testSK + " token@laptop":                       testSK,
		"restrict webauthn-sk-ecdsa-sha2-nistp256@openssh.com " + testSK:                                testSK,
		"ssh-ed25519-cert-v01@openssh.com " + testEdCrt + " c":                                          testEdCrt,
		"rsa-sha2-512-cert-v01@openssh.com " + testRSACrt + " c":                                        testRSACrt,
		"ssh-ed25519 " + testEd + "\r":                                                                  testEd,
		"ssh-ed25519 " + testEd + " laptop\r":                                                           testEd,
		"ssh-ed25519 " + testEd[:20] + "\v" + testEd[20:] + " ci@runner":                                testEd,
		"restrict ssh-ed25519 " + testEd[:40] + "\f" + testEd[40:] + " ci@runner":                       testEd,
		"# ssh-ed25519 " + testEd:                                                                       "",
		"from=x junk ssh-ed25519 " + testEd:                                                             "",
		`"a ssh-ed25519 ` + testEd:                                                                      "",
		"\vssh-ed25519 " + testEd:                                                                       "",
		"ssh-rsa " + testEd + " ci":                                                                     "",
		"ecdsa-sha2-nistp384 " + testEC + " ci":                                                         "",
		"ecdsa-sha2-nistp256 " + strings.TrimSuffix(testEC, "M=") + "N= ci":                             "",
		"ecdsa-sha2-nistp256 " + strings.TrimSuffix(testEC, "=") + " ci":                                "",
		"RSA " + testRSA + " ci":                                                                        "",
		"ssh-ed25519 " + testEd + "\x00old":                                                             testEd,
		"ssh-ed25519 " + testEd[:21] + "\x00" + testEd[21:]:                                             "",
		"\x00ssh-ed25519 " + testEd:                                                                     "",
		`environment="X=a\` + "\x00" + `" ssh-ed25519 ` + testEd2 + ` c" ssh-ed25519 ` + testEd:         "",
		"": "",
	} {
		got := ""
		if k, err := ParseAuthorizedKey(line); err == nil && k != nil {
			got = k.Blob
		}
		if got != want {
			t.Errorf("ParseAuthorizedKey(%q) = %q, want %q", line, got, want)
		}
		// The line's first record: busybox's awk, no server's, starts another at a NUL.
		cmd := exec.Command("awk", keyBlobAwk+"NR == 1 { print keyblob($0) }")
		cmd.Stdin = strings.NewReader(line + "\n")
		if out, err := cmd.Output(); err != nil || strings.TrimSuffix(string(out), "\n") != want {
			t.Errorf("keyblob(%q) = %q (%v), want %q", line, out, err, want)
		}
		if keygen != "" {
			f := filepath.Join(t.TempDir(), "authorized_keys")
			write(t, f, line+"\n")
			out, _ := exec.Command(keygen, "-lf", f).CombinedOutput()
			// A certificate's fingerprint is its key's to ssh-keygen, its whole blob's here.
			fp, _ := AuthorizedKey{Blob: want}.Fingerprint()
			if read := strings.Contains(string(out), " SHA256:"); read != (want != "") || (read && want != testEdCrt && want != testRSACrt && !strings.Contains(string(out), fp+" ")) {
				t.Errorf("ssh-keygen reads %q otherwise: %s", line, out)
			}
		}
		if want != "" && want != testEd2 {
			home := t.TempDir()
			keys := filepath.Join(home, ".ssh", "authorized_keys")
			write(t, keys, "ssh-ed25519 "+testEd2+" admin\n"+line+"\n")
			if code := removeKey(t, home, want); code != 0 || readFile(keys) != "ssh-ed25519 "+testEd2+" admin\n" {
				t.Errorf("the removal of %q's key: exit %d, left %q", line, code, readFile(keys))
			}
		}
	}
}

// One key is one identity: a key sshd reads in a form ssh-keygen does not write is read as the
// key it is, under the fingerprint sshd logs and ssh-keygen -l prints (ssh-keygen, the oracle
// where it reads the form), and is an odd line, no key to devopsy: never a way in to the last
// key's guard (KeysLeft, and keysLeft by the ways the operator read, none), removed by its id.
// sshd reads a name inside a blob as a C string, one NUL at its end taken
// (sshbuf_get_cstring); before 10.0 a plain key's short name, in any case
// (sshkey_type_from_name), which 10.0 reads as no key; RSA's other names (sshkey_from_blob); an
// RSA number with zeros before it (sshbuf_get_bignum2); WebAuthn's name inside a security key's
// ECDSA blob; a curve's name with a NUL at its end.
func TestKeyInAnotherForm(t *testing.T) {
	t.Parallel()
	keygen, _ := exec.LookPath("ssh-keygen")
	sk := testReblob(t, testSK, "webauthn-sk-ecdsa-sha2-nistp256@openssh.com", 0)
	for line, c := range map[string]struct {
		plain    string
		readByTo bool // ssh-keygen 10 reads it
	}{
		"ssh-ed25519 " + testReblob(t, testEd, "ssh-ed25519\x00", 0) + " laptop":                            {testEd, true},
		"restrict rsa-sha2-512 " + testReblob(t, testRSA, "ssh-rsa\x00", 0) + " ci":                         {testRSA, true},
		"cert-authority ecdsa-sha2-nistp256 " + testReblob(t, testEC, "ecdsa-sha2-nistp256\x00", 0) + " ca": {testEC, true},
		"ssh-ed25519 " + testReblob(t, testEd, "ED25519", 0) + " laptop":                                    {testEd, false},
		"restrict ssh-ed25519 " + testReblob(t, testEd, "ed25519", 0) + " ci":                               {testEd, false},
		"ssh-rsa " + testReblob(t, testRSA, "RSA", 0) + " laptop":                                           {testRSA, false},
		"rsa-sha2-256 " + testReblob(t, testRSA, "rsa", 0) + " laptop":                                      {testRSA, false},
		"ssh-rsa " + testReblob(t, testRSA, "rsa-sha2-512", 0) + " laptop":                                  {testRSA, true},
		"ssh-rsa " + testReblob(t, testRSA, "ssh-rsa", 1) + " laptop":                                       {testRSA, true},
		"sk-ecdsa-sha2-nistp256@openssh.com " + sk + " token":                                               {testSK, true},
		"ecdsa-sha2-nistp256 " + testCurve(t, testEC, "nistp256\x00") + " laptop":                           {testEC, true},
	} {
		said := line[:min(len(line), 60)] + "..."
		fp, _ := AuthorizedKey{Blob: c.plain}.Fingerprint()
		k, err := ParseAuthorizedKey(line)
		if err != nil || k == nil || k.Standard() || !k.LetsIn() {
			t.Errorf("%s: read %+v (%v), want a key in another form", said, k, err)
			continue
		}
		if got, _ := k.Fingerprint(); got != fp {
			t.Errorf("%s: %s, want %s, sshd's", said, got, fp)
		}
		if keygen != "" && c.readByTo {
			f := filepath.Join(t.TempDir(), "authorized_keys")
			write(t, f, line+"\n")
			if out, _ := exec.Command(keygen, "-lf", f).CombinedOutput(); !strings.Contains(string(out), fp+" ") {
				t.Errorf("ssh-keygen reads %s otherwise: %s", said, out)
			}
		}
		cmd := exec.Command("awk", keyBlobAwk+"{ print keyblob($0) }")
		cmd.Stdin = strings.NewReader(line + "\n")
		if out, err := cmd.Output(); err != nil || strings.TrimSpace(string(out)) != k.Blob {
			t.Errorf("keyblob(%s) = %q (%v), want its blob", said, out, err)
		}
		home := t.TempDir()
		keys := filepath.Join(home, ".ssh", "authorized_keys")
		write(t, keys, line+"\n")
		if read, odd := ParseAuthorizedKeys(line + "\n"); len(read) != 0 || len(odd) != 1 || odd[0].Key == nil || KeysLeft(keys) {
			t.Errorf("%s: keys %+v, odd %+v, a way in %v: want one odd line, no way in", said, read, odd, KeysLeft(keys))
		}
		write(t, keys, "ssh-ed25519 "+testEd2+" admin\n"+line+"\n")
		if code := removeLine(t, home, LineID(line)); code != 0 || readFile(keys) != "ssh-ed25519 "+testEd2+" admin\n" {
			t.Errorf("the removal of %s by its id: exit %d, left %q", said, code, readFile(keys))
		}
	}
}

// A line goes by its id, the hash of its bytes, under the keys' lock: wherever it moved since it
// was listed, a NUL in it included, every copy of it, and nothing else; an id no line has goes
// nowhere (exit 1).
func TestKeysRemoveLine(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	keys := filepath.Join(home, ".ssh", "authorized_keys")
	odd := "ssh-ed25519 " + testEd + "x\x00 more"
	write(t, keys, "ssh-ed25519 "+testEd2+" admin\n"+odd+"\n# note\n"+odd+"\nssh-ed25519 "+testEd+" laptop")
	if code := removeLine(t, home, LineID(odd)); code != 0 || readFile(keys) != "ssh-ed25519 "+testEd2+" admin\n# note\nssh-ed25519 "+testEd+" laptop\n" {
		t.Errorf("exit %d, left %q", code, readFile(keys))
	}
	if code := removeLine(t, home, LineID(odd)); code != 1 {
		t.Errorf("an id no line has: exit %d", code)
	}
	// The last line, with no newline after it.
	if code := removeLine(t, home, LineID("ssh-ed25519 "+testEd+" laptop")); code != 0 || readFile(keys) != "ssh-ed25519 "+testEd2+" admin\n# note\n" {
		t.Errorf("the last line: exit %d, left %q", code, readFile(keys))
	}
}

// An awk that ends a line at a NUL (busybox's) would split a line there on a rewrite, its rest
// a line of its own that sshd never read: an add and a removal refuse before anything changes,
// and a line's removal by its id, which goes by sed, works.
func TestKeysRefuseAnAwkThatSplitsAtANUL(t *testing.T) {
	t.Parallel()
	home, bin := t.TempDir(), t.TempDir()
	write(t, filepath.Join(bin, "flock"), "#!/bin/sh\nexit 0\n")
	awk, err := exec.LookPath("awk")
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(bin, "awk"), "#!/bin/sh\n[ -z \"${FAKE_NUL_AWK:-}\" ] || [ \"$1\" != 'END { print NR }' ] || { echo 2; exit 0; }\nexec "+awk+" \"$@\"\n")
	if err := testfile.Sha256Sum(bin); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"flock", "awk"} {
		if err := os.Chmod(filepath.Join(bin, f), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	keys := filepath.Join(home, ".ssh", "authorized_keys")
	const content = "ssh-ed25519 " + testEd + " admin\nssh-ed25519 " + testEd2 + " ci\njunk\n"
	write(t, keys, content)
	run := func(script, in string) int {
		cmd := exec.Command("sh", "-c", proofHead(true)+script)
		cmd.Env = []string{"HOME=" + home, "PATH=" + bin + ":/usr/bin:/bin", "FAKE_NUL_AWK=1"}
		cmd.Stdin = strings.NewReader(in)
		_ = cmd.Run()
		return cmd.ProcessState.ExitCode()
	}
	if code := run(KeysRemoveScript("", ""), removeInput(content, testEd2)); code != 1 || readFile(keys) != content {
		t.Errorf("a removal (%d): %q", code, readFile(keys))
	}
	if code := run(KeysAddScript("", ""), addInput("ssh-rsa "+testRSA+" new")); code != 1 || readFile(keys) != content {
		t.Errorf("an add (%d): %q", code, readFile(keys))
	}
	if code := run(KeysRemoveLineScript("", ""), LineID("junk")+"\n"); code != 0 || readFile(keys) != "ssh-ed25519 "+testEd+" admin\nssh-ed25519 "+testEd2+" ci\n" {
		t.Errorf("a line's removal by its id (%d): %q", code, readFile(keys))
	}
	// The same add with an awk that keeps a NUL in a line.
	cmd := exec.Command("sh", "-c", proofHead(true)+KeysAddScript("", ""))
	cmd.Env = []string{"HOME=" + home, "PATH=" + bin + ":/usr/bin:/bin"}
	cmd.Stdin = strings.NewReader(addInput("ssh-rsa " + testRSA + " new"))
	if err := cmd.Run(); err != nil || !strings.Contains(readFile(keys), testRSA) {
		t.Errorf("the add with an awk that keeps a NUL (%v): %q", err, readFile(keys))
	}
}

// removeLine runs KeysRemoveLineScript for the deploy user's keys in home, id on stdin: its exit.
func removeLine(t *testing.T, home, id string) int {
	t.Helper()
	bin := t.TempDir()
	write(t, filepath.Join(bin, "flock"), "#!/bin/sh\nexit 0\n")
	if err := os.Chmod(filepath.Join(bin, "flock"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := testfile.Sha256Sum(bin); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", proofHead(true)+KeysRemoveLineScript("", ""))
	cmd.Env = []string{"HOME=" + home, "PATH=" + bin + ":/usr/bin:/bin"}
	cmd.Stdin = strings.NewReader(id + "\n")
	if out, _ := cmd.CombinedOutput(); cmd.ProcessState.ExitCode() != 0 {
		t.Logf("%s", out)
	}
	return cmd.ProcessState.ExitCode()
}

// testReblob is blob's key with name as the type name inside the blob (its first string), and
// zeros zero bytes before its second (an RSA key's e).
func testReblob(t *testing.T, blob, name string, zeros int) string {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(blob)
	if err != nil {
		t.Fatal(err)
	}
	var fields [][]byte
	for len(raw) >= 4 {
		n := binary.BigEndian.Uint32(raw)
		fields, raw = append(fields, raw[4:4+n]), raw[4+n:]
	}
	fields[0] = []byte(name)
	fields[1] = append(make([]byte, zeros), fields[1]...)
	var out []byte
	for _, f := range fields {
		out = sshString(out, f)
	}
	return base64.StdEncoding.EncodeToString(out)
}

// testCurve is an ECDSA blob with curve as the curve's name inside it (its second string).
func testCurve(t *testing.T, blob, curve string) string {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(blob)
	if err != nil {
		t.Fatal(err)
	}
	b := blobReader(raw)
	name, _ := b.str()
	b.str()
	return base64.StdEncoding.EncodeToString(append(sshString(sshString(nil, name), []byte(curve)), b...))
}

// removeKey runs KeysRemoveScript for the deploy user's keys in home, stdin blob as the
// operator's devopsy sends it: its exit.
func removeKey(t *testing.T, home, blob string) int {
	t.Helper()
	bin := t.TempDir()
	write(t, filepath.Join(bin, "flock"), "#!/bin/sh\nexit 0\n")
	if err := os.Chmod(filepath.Join(bin, "flock"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", proofHead(true)+KeysRemoveScript("", ""))
	cmd.Env = []string{"HOME=" + home, "PATH=" + bin + ":/usr/bin:/bin"}
	cmd.Stdin = strings.NewReader(removeInput(readFile(filepath.Join(home, ".ssh", "authorized_keys")), blob))
	if out, _ := cmd.CombinedOutput(); cmd.ProcessState.ExitCode() != 0 {
		t.Logf("%s", out)
	}
	return cmd.ProcessState.ExitCode()
}

// addInput is KeysAddScript's stdin for line, as the operator's devopsy sends it: the key's token
// as ParseAuthorizedKey reads it (keyToken), then the line.
func addInput(line string) string {
	k, err := ParseAuthorizedKey(line)
	if err != nil || k == nil {
		return "\n" + line + "\n"
	}
	return keyToken(*k) + "\n" + line + "\n"
}

// keyCall says whether got is one call of the writer for kind's lines on its stdin, lines,
// --for project where it is one.
func keyCall(got, kind, project, lines string) bool {
	call, in, _ := strings.Cut(got, "\n")
	want := "line " + kind + " --pid * --result ok --key-line"
	if project != "" {
		want += " --for " + project
	}
	ok, _ := filepath.Match(want, call)
	return ok && in == lines
}

// A file has a key left when it holds one anyone logs in with, read as sshd reads it
// (TestKeyBlobOneReading): a commented-out key, a sync's key (which only does its sync's
// requests), a line that only names a type and one whose quoted option holds a key's words are
// none. The
// door's refusal of a keyless user (KeysLeft) and the deploy user's last key's guard
// (keysLeft, in its script) read it one way.
func TestKeysLeftOneRule(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	const key = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIEuaxIKUCdcH/5b0njntAmDSby4e2SdCbfB+x/kDNl8g"
	for content, want := range map[string]bool{
		"":                          false,
		"# " + key + " retired\n\n": false,
		`restrict,command="devopsy --sync-child 1.0a1b2c /srv/x vm2:x" ` + key + " devopsy-sync-1.0a1b2c\n": false,
		key + " laptop\n":                                                  true,
		RestrictedKeyOptions + " " + key + " ci\n":                         true,
		"ssh-ed25519 not*base64 laptop\n":                                  false,
		"ssh-ed25519\n":                                                    false,
		"the old ssh-ed25519 key went on 2026-01-01\n":                     false,
		`command="check ssh-ed25519 ` + testEd2 + ` --strict" junk` + "\n": false,
		"rsa-sha2-512 " + testRSA + " ci\r\n":                              true,
		"ssh-ed25519 " + testEd + " devopsy-sync-1.0a1b2c\r\n":             false,
	} {
		f := filepath.Join(dir, "keys")
		write(t, f, content)
		// The ways in the operator read, and a blob a quoted option holds, which is none.
		keys, _ := ParseAuthorizedKeys(content)
		in := filepath.Join(dir, "in")
		now := ClockAt(time.Now())
		write(t, in, now.Local+" "+now.UTC+"\n"+KeysRemoveInput(nil, append(WaysIn(keys, now), AuthorizedKey{Blob: testEd2})))
		shell := exec.Command("sh", "-c", keysLeft(`"$1"`, `"$2"`), "sh", in, f).Run() == nil
		if got := KeysLeft(f); got != want || shell != want {
			t.Errorf("%q: KeysLeft %v, the script's %v, want %v", content, got, shell, want)
		}
	}
	if KeysLeft(filepath.Join(dir, "missing")) {
		t.Error("a missing file has keys")
	}
}

// A project user's keys are found by two: the --for scripts, from the deploy user's
// environment, and --authorized-keys, from sshd's (DoorKeysFile). Both are one file, wherever
// the deploy user's config is (DEVOPSY_HOME, XDG_CONFIG_HOME, else ~/.config).
//
// Not parallel: it sets DEVOPSY_HOME, XDG_CONFIG_HOME and HOME (t.Setenv).
func TestDoorKeysFileOneRule(t *testing.T) {
	bin := t.TempDir()
	if err := testfile.Write(filepath.Join(bin, "id"), []byte("#!/bin/sh\n[ \"$1\" = -u ] && echo 10002 || echo devopsy\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, env := range [][2]string{{"DEVOPSY_HOME", t.TempDir()}, {"XDG_CONFIG_HOME", t.TempDir()}, {"HOME", t.TempDir()}} {
		t.Setenv("DEVOPSY_HOME", "")
		t.Setenv("XDG_CONFIG_HOME", "")
		t.Setenv(env[0], env[1])
		cmd := exec.Command("sh", "-c", keysPrelude("devopsy-shop")+`printf '%s' "$f"`)
		cmd.Env = append(os.Environ(), "PATH="+bin+":/usr/bin:/bin")
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s: %v", env[0], err)
		}
		if want := DoorKeysFile("devopsy-shop"); string(out) != want {
			t.Errorf("%s: the script's %s, --authorized-keys's %s", env[0], out, want)
		}
	}
}

// The end of a project user's processes (EndUserArgs) runs outside Docker's AppArmor profile:
// docker-default lets a container signal only its own peers ("signal (send,receive)
// peer=docker-default"), never the host's unconfined processes, so on a host with AppArmor on,
// as Debian and Ubuntu ship it, its kills would reach none of the user's. The end-to-end
// servers run Docker with no AppArmor, so only this test keeps it.
func TestEndUserSignalsPastAppArmor(t *testing.T) {
	t.Parallel()
	args := EndUserArgs("50001", "devopsy-shop", "/usr/local/bin/devopsy")
	unconfined := slices.Contains(args, "--privileged")
	for i, a := range args {
		if a == "--security-opt" && i+1 < len(args) && strings.HasPrefix(args[i+1], "apparmor=unconfined") {
			unconfined = true
		}
		if strings.HasPrefix(a, "--security-opt=apparmor=unconfined") {
			unconfined = true
		}
	}
	if !unconfined {
		t.Errorf("the end's container runs under docker-default's AppArmor, which signals no host process: %q", args)
	}
}

// A project user's key removal whose end failed (Docker restarting, the util image not
// building) or was cut is marked, and the next edit of the user's keys ends the user: what the
// removed key left running would otherwise keep the door, behind a kept key.
func TestKeysRemoveEndIsAskedAgain(t *testing.T) {
	t.Parallel()
	home, bin := t.TempDir(), t.TempDir()
	calls, fails := filepath.Join(bin, "calls"), filepath.Join(bin, "fails")
	for name, body := range map[string]string{
		"flock":   "exit 0",
		"id":      `case "$1" in -nG) echo devopsy ;; -u) [ "$2" = devopsy-shop ] && echo 10002 || /usr/bin/id -u ;; *) exit 1 ;; esac`,
		"devopsy": `echo "devopsy $*" >>` + calls + `; [ ! -e ` + fails + ` ]`,
	} {
		if err := testfile.Write(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	keys := filepath.Join(home, "door", "keys", "devopsy-shop")
	remove := func(blob string) (int, string) {
		t.Helper()
		os.Remove(calls)
		cmd := exec.Command("sh", "-c", proofHead(true)+KeysRemoveScript("devopsy-shop", ""))
		cmd.Env = []string{"HOME=" + home, "DEVOPSY_HOME=" + home, "PATH=" + bin + ":/usr/bin:/bin"}
		cmd.Stdin = strings.NewReader(blob + "\n\n")
		out, _ := cmd.CombinedOutput()
		got, _ := os.ReadFile(calls)
		return cmd.ProcessState.ExitCode(), string(out) + string(got)
	}
	ended := func(out string) bool { return strings.Contains(out, "devopsy "+EndProjectUserFlag+" devopsy-shop\n") }
	write(t, keys, "ssh-ed25519 "+testEd+" ci\nssh-ed25519 "+testEd2+" laptop\n")
	write(t, fails, "")
	// The control: the end is asked, fails, and the key is gone with the other kept.
	if code, out := remove(testEd); code == 0 || !ended(out) || strings.Contains(readFile(keys), testEd) || !strings.Contains(readFile(keys), testEd2) {
		t.Fatalf("the control: an end that failed (%d):\n%s\n%s", code, out, readFile(keys))
	}
	// What failed is over (Docker is back): the operator asks again.
	os.Remove(fails)
	if code, out := remove(testEd); !ended(out) {
		t.Errorf("the removal asked again (%d) ends nothing: what the removed key left running stays, behind a kept key's door:\n%s", code, out)
	}
}

// A user's removal that did not see itself through (DoorRemovingFile) is finished by the next
// listing of its keys too, under their lock: its keys emptied there (sshd takes them from the
// file alone), then the end, which does the rest of the removal. A key's removal's mark alone
// leaves the keys as they are.
func TestKeysListingFinishesARemoval(t *testing.T) {
	t.Parallel()
	home, bin := t.TempDir(), t.TempDir()
	calls := filepath.Join(bin, "calls")
	for name, body := range map[string]string{
		"flock":   "exit 0",
		"id":      `case "$1" in -nG) echo devopsy ;; -u) [ "$2" = devopsy-shop ] && echo 10002 || /usr/bin/id -u ;; *) exit 1 ;; esac`,
		"devopsy": `echo "devopsy $*" >>` + calls,
	} {
		if err := testfile.Write(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	keys := filepath.Join(home, "door", "keys", "devopsy-shop")
	list := func() string {
		t.Helper()
		os.Remove(calls)
		cmd := exec.Command("sh", "-c", KeysReadScript("devopsy-shop", ""))
		cmd.Env = []string{"HOME=" + home, "DEVOPSY_HOME=" + home, "PATH=" + bin + ":/usr/bin:/bin"}
		out, _ := cmd.CombinedOutput()
		got, _ := os.ReadFile(calls)
		return string(out) + string(got)
	}
	key := "ssh-ed25519 " + testEd2 + " laptop\n"
	write(t, keys, key)
	write(t, keys+".ending", "")
	if out := list(); !strings.Contains(out, "devopsy "+EndProjectUserFlag+" devopsy-shop") || readFile(keys) != key {
		t.Errorf("a key's removal's end settled by a listing (its keys kept):\n%s\n%q", out, readFile(keys))
	}
	write(t, keys+".removing", "shop\n")
	write(t, keys+".ending", "")
	if out := list(); !strings.Contains(out, "devopsy "+EndProjectUserFlag+" devopsy-shop") || strings.Contains(readFile(keys), "ssh-") {
		t.Errorf("a user's removal finished by a listing (its keys emptied):\n%s\n%q", out, readFile(keys))
	}
}

// The --ssh-keys scripts run no prelude: where the server records its deploy user, they ask the
// server's devopsy's check of the login first (DeployUserCheckFlag), so a login the record does not name, in
// the docker group, writes no key (a project user's in a door directory of its own home, which
// sshd never asks) and the script fails.
func TestKeysScriptsRefuseAnotherLogin(t *testing.T) {
	t.Parallel()
	home, bin, root := t.TempDir(), t.TempDir(), t.TempDir()
	for name, body := range map[string]string{
		"flock":   "exit 0",
		"id":      `case "$1" in -nG) echo admin docker ;; -un) echo admin ;; -u) [ "${2:-}" = devopsy-shop ] && echo 10002 || echo 1001 ;; *) exit 1 ;; esac`,
		"devopsy": `case "$1" in ` + DeployUserCheckFlag + `) echo "devopsy: error: W0009: this login is not the server's deploy user" >&2; exit ` + strconv.Itoa(SettingsRefusedExit) + ` ;; esac`,
	} {
		if err := testfile.Write(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(root, setup.DeployUserFile), setup.DeployUserText("deploy"))
	keys := filepath.Join(home, "door", "keys", "devopsy-shop")
	cmd := exec.Command("sh", "-c", proofHead(true)+KeysAddScript("devopsy-shop", "vm1"))
	cmd.Env = []string{"HOME=" + home, "DEVOPSY_HOME=" + home, "PATH=" + bin + ":/usr/bin:/bin", HostRootEnv + "=" + root}
	cmd.Stdin = strings.NewReader("ssh-ed25519 " + testEd + " laptop\n")
	out, err := cmd.CombinedOutput()
	if err == nil || readFile(keys) != "" {
		t.Errorf("a login the record does not name authorized a project user's key (%v), in a directory sshd never asks:\n%s\n%q", err, out, readFile(keys))
	}
}

// A project user's server command is refused with the deploy user's name on stdout: the one the
// server's record names, else the owner of the devopsy it runs, found past the session head's
// devopsy function; a record naming several lines is no one's, and the owner answers.
func TestAskedAsProjectUserNamesTheDeployUser(t *testing.T) {
	t.Parallel()
	bin, root := t.TempDir(), t.TempDir()
	if err := testfile.Write(filepath.Join(bin, "id"), []byte("#!/bin/sh\necho devopsy-shop "+DoorGroup+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := testfile.Write(filepath.Join(bin, "devopsy"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ask := func() (string, int) {
		t.Helper()
		cmd := exec.Command("sh", "-c", proofHead(false)+askedAsProjectUser)
		cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", HostRootEnv + "=" + root}
		out, _ := cmd.Output()
		return string(out), cmd.ProcessState.ExitCode()
	}
	write(t, filepath.Join(root, setup.DeployUserFile), setup.DeployUserText("deploy"))
	if out, code := ask(); code != AskedAsProjectUser || out != "deploy\n" {
		t.Errorf("the record's (%d): %q", code, out)
	}
	write(t, filepath.Join(root, setup.DeployUserFile), "deploy\nadmin\n")
	owner, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	if out, code := ask(); code != AskedAsProjectUser || out != owner.Username+"\n" {
		t.Errorf("several lines, the owner's (%d): %q", code, out)
	}
}

// A restricted key keeps its file's own options, written first, and restrict last: sshd takes a
// later option over an earlier one (checked against OpenSSH's: restrict,pty gives a pty back,
// pty,restrict does not), so a narrower command=, from= or expiry-time the file gives stays,
// and what would give back what restrict takes (pty, port-forwarding, agent and X11
// forwarding, user-rc) goes, as does a restrict of its own.
func TestRestrictedOptions(t *testing.T) {
	t.Parallel()
	for opts, want := range map[string]string{
		"": "restrict",
		`command="echo hi, there",from="10.0.0.0/8",expiry-time="20300101"`:    `command="echo hi, there",from="10.0.0.0/8",expiry-time="20300101",restrict`,
		`restrict,pty,Port-Forwarding,agent-forwarding,x11-forwarding,user-rc`: "restrict",
		`no-pty,from="1.2.3.4",RESTRICT`:                                       `no-pty,from="1.2.3.4",restrict`,
	} {
		if got := RestrictedOptions(opts); got != want {
			t.Errorf("%q: %q, want %q", opts, got, want)
		}
	}
}

// A key reads as restricted as sshd restricts it: restrict among its options in any case, as
// sshd reads an option's name, with nothing after it that gives back a pty, a forward or
// ~/.ssh/rc; its line in the activity log says so. A restrict in a value is none.
func TestRestrictedAsSSHDReadsIt(t *testing.T) {
	t.Parallel()
	const blob = "AAAAC3NzaC1lZDI1NTE5AAAAIAT9Yfer/06vbL5hQlTJDcl3DQt7CM0AclRLnutAwbFK"
	for _, opts := range []string{"restrict", "Restrict", `command="backup",RESTRICT`, "pty,restrict"} {
		k, err := ParseAuthorizedKey(opts + " ssh-ed25519 " + blob + " ci@runner")
		if err != nil || k == nil {
			t.Fatalf("%s: %v", opts, err)
		}
		if !k.Restricted() {
			t.Errorf("%s: a key sshd restricts reads as one it does not", opts)
		}
	}
	// restrict, then what gives back what it takes: sshd lets in a pty, and the key is not
	// restricted.
	// A restrict within a value is none.
	for _, opts := range []string{"restrict,pty", "Restrict,Port-Forwarding", `restrict,command="a,b",user-rc`, `from="*,!restrict"`} {
		if k, _ := ParseAuthorizedKey(opts + " ssh-ed25519 " + blob + " ci@runner"); k == nil || k.Restricted() {
			t.Errorf("%s: a key sshd lets a pty or a forward reads as restricted", opts)
		}
	}
}
