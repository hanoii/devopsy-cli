package remote

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// A refusal on a mark (markRefusal, a release's, a rollback's and a reload's partialGuard) and a
// reload's refusal of a cut activation (cutRefusal) set the activity's result before they say
// why: a say that fails (its session gone) ends the script under set -e refused all the same.
func TestRefusalsSetTheirResultBeforeTheySay(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("no flock: the record's lock")
	}
	tg := &Target{Name: "prod", Host: "vm1", Path: "shop/prod"}
	for name, c := range map[string]struct {
		file, text, refusal string
	}{
		"mark": {SyncIncompleteFile, IncompleteLine("2026-12-01 14:02:11", "vm1:prod", IncompleteCopy, "the sync was cut", ""),
			markRefusal(tg, "nothing reloaded", syncFixes(tg), activity.ResultRefused, "exit 1")},
		"cut": {ActivatingFile, "r2\trelease\tr1\t\n", cutRefusal(tg)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			base := filepath.Join(dir, "base")
			if err := os.MkdirAll(base, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := testfile.Write(filepath.Join(base, c.file), []byte(c.text), 0o600); err != nil {
				t.Fatal(err)
			}
			// The server's devopsy: its writer's calls logged, every --say failing as on a session
			// gone.
			calls := filepath.Join(dir, "calls")
			fake := "#!/bin/sh\ncase \"$1\" in\n--say) exit 1 ;;\n" + ActivityWriteFlag + ") shift; printf '%s\\n' \"$*\" >>" + Quote(calls) + " ;;\nesac\nexit 0\n"
			if err := os.Mkdir(filepath.Join(dir, "bin"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := testfile.Write(filepath.Join(dir, "bin", "devopsy"), []byte(fake), 0o755); err != nil {
				t.Fatal(err)
			}
			script := "set -eu\nbase=" + Quote(base) + "\n" + readMark + NoExit255 + activityHelpers(activity.KindReload, tg.Path) + "act_start\n" + c.refusal + "echo went on\n"
			cmd := exec.Command("sh", "-c", script)
			cmd.Env = append(os.Environ(), "PATH="+filepath.Join(dir, "bin")+":/usr/bin:/bin")
			out, _ := cmd.CombinedOutput()
			var end string
			for _, l := range strings.Split(readFile(calls), "\n") {
				if strings.HasPrefix(l, "end ") {
					end = l
				}
			}
			if !strings.Contains(end, "--result "+activity.ResultRefused) {
				t.Errorf("a refusal whose say failed ended as %q, want refused:\n%s", end, out)
			}
		})
	}
}

// A release with release snapshots on a server that keeps one release is refused before anything
// changed (releaseSnapshotSetup), its result set before it says why, as every refusal's.
func TestKeepRefusalSetsItsResultBeforeItSays(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("no flock: the record's lock")
	}
	on := &Target{Name: "prod", Host: "h", Path: "app/prod", Mode: ModeImage, SnapshotsRelease: SnapshotSetting{Enabled: true, Keep: 1}}
	dir := t.TempDir()
	base, bin, calls := filepath.Join(dir, "base"), filepath.Join(dir, "bin"), filepath.Join(dir, "calls")
	rel := filepath.Join(base, "releases", "2")
	for _, d := range []string{rel, bin} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// The server's devopsy: what the script's writer is asked, and an error's --say failing, as
	// a write to a session gone does.
	fake := "#!/bin/sh\ncase \"$1\" in\n" + SayFlag + ") [ \"$2\" != error ] || exit 1 ;;\n" + ActivityWriteFlag + ") shift; printf '%s\\n' \"$*\" >>" + Quote(calls) + " ;;\nesac\nexit 0\n"
	if err := testfile.Write(filepath.Join(bin, "devopsy"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	script := "set -eu\nroot=" + Quote(dir) + " base=" + Quote(base) + " rel=" + Quote(rel) + " snaps=" + Quote(filepath.Join(base, "snapshots")) + " id=2 prev=releases/1 keep=1 max_keep=5\n" +
		NoExit255 + activityHelpers(activity.KindRelease, on.Path) + "act_start --release 2\nact_ph=images\n" + NotLive + releaseSnapshotSetup(on, "app-prod", false) + "echo went on\n"
	cmd := exec.Command("sh", "-c", script)
	cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
	out, _ := cmd.CombinedOutput()
	end := ""
	for _, l := range strings.Split(readFile(calls), "\n") {
		if strings.HasPrefix(l, "end ") {
			end = l
		}
	}
	if code := cmd.ProcessState.ExitCode(); code == 0 || strings.Contains(string(out), "went on") {
		t.Fatalf("a server keeping one release was not refused (%d):\n%s", code, out)
	}
	if !strings.Contains(end, "--result "+activity.ResultRefused) {
		t.Errorf("the keep refusal whose say failed ended as %q, want refused:\n%s", end, out)
	}
}

// A check's exit decides the activity's result (not_live's checked mode, act_checked): only the
// checks' refusal codes read as refused, a lock given up as busy (its 75 the script's exit), an
// interrupt as cancelled, and anything else, a check that crashed, as failed. The script's exit
// is the check's as Go gives it too (CheckedExit, checkedExit): one rule on both sides.
func TestCheckExitDecidesTheResult(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("no flock: the record's lock")
	}
	for _, c := range []struct {
		exit, result string
		code         int
	}{
		{strconv.Itoa(CheckRefusedExit), activity.ResultRefused, 1},
		{strconv.Itoa(CheckStartAgain), activity.ResultRefused, 1},
		{strconv.Itoa(LockGaveUpExit), activity.ResultBusy, LockGaveUpExit},
		{"130", activity.ResultCancelled, 1},
		{"1", activity.ResultFailed, 1},
		{"2", activity.ResultFailed, 1},
	} {
		t.Run(c.exit, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			base, bin, calls := filepath.Join(dir, "base"), filepath.Join(dir, "bin"), filepath.Join(dir, "calls")
			rel := filepath.Join(base, "releases", "2")
			for _, d := range []string{rel, bin} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			// The server's devopsy: what the script's writer is asked.
			fake := "#!/bin/sh\ncase \"$1\" in\n" + ActivityWriteFlag + ") shift; printf '%s\\n' \"$*\" >>" + Quote(calls) + " ;;\nesac\nexit 0\n"
			if err := testfile.Write(filepath.Join(bin, "devopsy"), []byte(fake), 0o755); err != nil {
				t.Fatal(err)
			}
			script := "set -eu\nbase=" + Quote(base) + " rel=" + Quote(rel) + " id=2\n" + NoExit255 +
				activityHelpers(activity.KindRelease, "shop/prod") + "act_start --release 2\n" + NotLive +
				"sh -c 'exit " + c.exit + "' || not_live $? " + NotLiveChecked + "\necho went on\n"
			cmd := exec.Command("sh", "-c", script)
			cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
			out, _ := cmd.CombinedOutput()
			end := ""
			for _, l := range strings.Split(readFile(calls), "\n") {
				if strings.HasPrefix(l, "end ") {
					end = l
				}
			}
			if !strings.Contains(end, "--result "+c.result+" ") && !strings.HasSuffix(end, "--result "+c.result) {
				t.Errorf("a check's exit %s ended as %q, want %s:\n%s", c.exit, end, c.result, out)
			}
			if code := cmd.ProcessState.ExitCode(); code != c.code || strings.Contains(string(out), "went on") {
				t.Errorf("a check's exit %s ended the script %d, want %d:\n%s", c.exit, code, c.code, out)
			}
			if n, _ := strconv.Atoi(c.exit); CheckedExit(n) != c.code {
				t.Errorf("a check's exit %s as Go gives it: %d, want %d", c.exit, CheckedExit(n), c.code)
			}
		})
	}
}

// An operation's record is made 0600 whatever the session's umask (act_start): it holds what the
// log keeps from other users, the session's claims (by, from, run), its op and login.
func TestRecordKeptFromOthers(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("no flock: the record's lock")
	}
	dir := t.TempDir()
	base := filepath.Join(dir, "base")
	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(base, 0o755); err != nil {
		t.Fatal(err)
	}
	// The writer's start as the real one ends it: the new name renamed to the record's.
	fake := "#!/bin/sh\n[ \"$1 $2\" != \"" + ActivityWriteFlag + " start\" ] || mv \"$5" + activity.NewSuffix + "\" \"$5\"\nexit 0\n"
	if err := testfile.Write(filepath.Join(dir, "bin", "devopsy"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	script := "umask 022\nset -eu\nbase=" + Quote(base) + "\n" + activityHelpers(activity.KindRelease, "shop/prod") + "act_start --release 1\n[ -n \"$act_started\" ] && echo \"$act_rec\"\n"
	cmd := exec.Command("sh", "-c", script)
	cmd.Env = append(os.Environ(), "PATH="+filepath.Join(dir, "bin")+":/usr/bin:/bin")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v:\n%s", err, out)
	}
	fi, err := os.Stat(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatalf("no record: %v\n%s", err, out)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		t.Errorf("the record is %v: others read the session's claims", fi.Mode().Perm())
	}
}

// matchLine says whether one of got's lines matches pattern (filepath.Match).
func matchLine(got, pattern string) bool {
	for _, l := range strings.Split(got, "\n") {
		if ok, _ := filepath.Match(pattern, l); ok {
			return true
		}
	}
	return false
}

// act_try, the head's optional line: where the server lists the feature, the writer runs with
// the words after it, its stdin /dev/null (but for --key-line, whose lines come on it) and the
// script's fd 4 and 9 closed, its failure and its output dropped; where it does not, no writer
// starts. With no $server_features (a script with no prelude, under set -u), act_try reads them
// itself once from the server's devopsy (--release-settings), a devopsy that fails or lists none
// taken for none. Either way it says nothing and the script goes on. A writer that hangs is
// ended by its bound where coreutils' timeout is there.
func TestActTry(t *testing.T) {
	t.Parallel()
	bin, dir := t.TempDir(), t.TempDir()
	calls := filepath.Join(dir, "calls")
	// Not write's: its fake devopsy runs the real writer.
	if err := testfile.Write(filepath.Join(bin, "devopsy"), []byte("#!/bin/sh\n"+
		`[ "$1" != --release-settings ] || { echo "$1" >>`+calls+`; [ -z "${FAKE_FEATURES:-}" ] || echo "features=$FAKE_FEATURES"; exit 0; }`+"\n"+
		`{ printf '%s|' "$@"; [ -e /dev/fd/4 ] && printf 'fd4 '; [ -e /dev/fd/9 ] && printf 'fd9 '; read -r in && printf 'stdin(%s) ' "$in"; echo; } >>`+calls+"\n"+
		"[ -z \"${FAKE_HANG:-}\" ] || sleep 30\necho said; echo said >&2; exit 3\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(t *testing.T, features, words string, env ...string) string {
		t.Helper()
		script := "set -eu\n" + headDevopsy + features + "exec 4>" + filepath.Join(dir, "four") + " 9>" + filepath.Join(dir, "nine") + "\n" +
			"act_try " + ActivityExecFeature + " " + words + "\nact_try " + ActivityExecFeature + " line shell-host\necho went on\n"
		cmd := exec.Command("sh", "-c", script)
		cmd.Env = append([]string{"PATH=" + bin + ":/usr/bin:/bin"}, env...)
		cmd.Stdin = strings.NewReader("a session's input\n")
		out, err := cmd.CombinedOutput()
		if err != nil || string(out) != "went on\n" {
			t.Errorf("%v: %q", err, out)
		}
		b, _ := os.ReadFile(calls)
		_ = os.Remove(calls)
		return string(b)
	}
	line := "line shell-host --env 'shop/prod'"
	if got := run(t, "server_features=' a "+ActivityExecFeature+" b '\n", line); got != ActivityWriteFlag+"|line|shell-host|--env|shop/prod|\n"+ActivityWriteFlag+"|line|shell-host|\n" {
		t.Errorf("listed: %q", got)
	}
	if got := run(t, "server_features=' a b '\n", line); got != "" {
		t.Errorf("not listed: %q", got)
	}
	// Read once, for both calls.
	if got := run(t, "", line, "FAKE_FEATURES=a "+ActivityExecFeature); got != "--release-settings\n"+ActivityWriteFlag+"|line|shell-host|--env|shop/prod|\n"+ActivityWriteFlag+"|line|shell-host|\n" {
		t.Errorf("no features, read: %q", got)
	}
	if got := run(t, "", line); got != "--release-settings\n" {
		t.Errorf("no features, none listed: %q", got)
	}
	if got := run(t, "", line, "PATH=/usr/bin:/bin"); got != "" {
		t.Errorf("no devopsy: %q", got)
	}
	if got := run(t, "server_features=' "+ActivityExecFeature+" '\n", "line ssh-key-added --key-line"); !strings.HasPrefix(got, ActivityWriteFlag+"|line|ssh-key-added|--key-line|stdin(a session's input) \n") {
		t.Errorf("--key-line's stdin: %q", got)
	}
	// act_gave_up: its lock and words, what asked (the script's AskedEnv, its prelude's, whatever
	// kind its helpers set after) and the environment, each left out when empty.
	gaveUp := "server_features=' " + ActivityAccessFeature + " '\nact_env=shop/prod " + AskedEnv + "=vars-set\n"
	if got := run(t, gaveUp+"act_kind=inherit\n", "line shell-host\nact_gave_up release 'the release running on @prod'"); !matchLine(got, ActivityWriteFlag+"|note|lock-gave-up|--lock|release|--held|the release running on @prod|--asked|vars-set|--env|shop/prod|--pid|*|") {
		t.Errorf("act_gave_up under an operation: %q", got)
	}
	if got := run(t, gaveUp+"act_env= "+AskedEnv+"=--ssh-keys\n", "line shell-host\nact_gave_up keys"); !matchLine(got, ActivityWriteFlag+"|note|lock-gave-up|--lock|keys|--asked|--ssh-keys|--pid|*|") {
		t.Errorf("act_gave_up with none: %q", got)
	}
	if _, err := exec.LookPath("timeout"); err == nil {
		if got := run(t, "server_features=' "+ActivityExecFeature+" '\n", line, "FAKE_HANG=1"); !strings.HasPrefix(got, ActivityWriteFlag) {
			t.Errorf("a writer that hangs: %q", got)
		}
	}
}

// Every script devopsy sends runs here on a released environment with a lock always held: each
// note a wait given up writes names what asked, set once where the script's prelude is built
// (basePrelude's AskedEnv), before any wait: a wait that gives up before an operation's helpers
// writes no operation, and its note is all the log holds of it. A script a job builds names
// the job's kind, whichever job it is part of (a sync's, a reset's, a release's, an
// --inherit's): the job passes it to each.
func TestEveryLockGaveUpNoteNamesWhatAsked(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	// A lock always held: every wait for it gives up at once.
	write(t, filepath.Join(bin, "flock"), "#!/bin/sh\nexit 1\n")
	write(t, filepath.Join(bin, "devopsy"), "#!/bin/sh\n"+sayCase()+"[ \"$1\" != --stdin-guard ] || exec cat\n"+
		"[ \"$1\" != --release-settings ] || printf 'root=%s\\nimages=%s\\nkeep=5\\nmax_keep=5\\nfeatures=%s\\n' \"$FAKE_ROOT\" \"$FAKE_ROOT\" \""+FeaturesList()+"\"\n")
	for _, f := range []string{"flock", "devopsy"} {
		if err := os.Chmod(filepath.Join(bin, f), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	note := regexp.MustCompile(`^note ` + activity.KindLockGaveUp + ` .* --asked ([a-z-]+) `)
	// asked runs script on allScripts' target, released, with a snapshot: the word each note
	// names, "" for a note that names none.
	asked := func(script string) []string {
		root := t.TempDir()
		base := filepath.Join(root, "it's app", "prod")
		for _, d := range []string{"releases/20261005120000/code/.devopsy", "shared", "snapshots/20261025120000"} {
			if err := os.MkdirAll(filepath.Join(base, d), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Symlink("releases/20261005120000/code", filepath.Join(base, "current")); err != nil {
			t.Fatal(err)
		}
		lines := filepath.Join(root, "lines")
		ctx, cancel := context.WithTimeout(context.Background(), startWait)
		defer cancel()
		cmd := exec.CommandContext(ctx, "sh", "-c", proofHead(true)+script)
		cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "HOME=" + root, "FAKE_ROOT=" + root, "FAKE_ACTIVITY=" + lines}
		cmd.Stdin = strings.NewReader("")
		cmd.WaitDelay = time.Second
		_ = cmd.Run()
		var words []string
		for _, l := range strings.Split(readFile(lines), "\n") {
			if strings.HasPrefix(l, "note "+activity.KindLockGaveUp+" ") {
				m := note.FindStringSubmatch(l + " ")
				words = append(words, append(m, "", "")[1])
			}
		}
		return words
	}
	scripts := allScripts()
	var names []string
	for name := range scripts {
		names = append(names, name)
	}
	sort.Strings(names)
	notes := 0
	for _, name := range names {
		for _, w := range asked(scripts[name]) {
			notes++
			if w == "" {
				t.Errorf("%s: its wait given up names nothing that asked", name)
			}
		}
	}
	// Most scripts start by a wait: fewer notes is a harness that ran none of them.
	if notes < 30 {
		t.Errorf("%d notes of %d scripts", notes, len(names))
	}
	tg := &Target{Name: "prod", Host: "h", Path: "it's app/prod", Mode: ModeImage}
	for _, job := range []string{activity.KindSync, activity.KindReset, activity.KindRelease, activity.KindInherit} {
		built := map[string]string{
			"inherit write":   InheritWriteScript(tg, nil, "", "vm1:prod", job),
			"inherit pending": InheritWriteScript(tg, nil, "1.2", "vm1:prod", job),
			"inherit first":   InheritWriteScript(tg, []string{"A"}, "", "vm1:prod", job),
			"holder":          HolderScript(tg, "app-prod", &SyncOptions{From: "vm1:prod", ID: "1.2", Reset: job == activity.KindReset}, job),
			"upload":          UploadScript(tg, job, true),
		}
		for name, script := range built {
			if got := asked(script); len(got) == 0 || slices.ContainsFunc(got, func(w string) bool { return w != job }) {
				t.Errorf("a %s's %s: its waits given up name %q", job, name, got)
			}
		}
	}
}

// What a session claims of who runs it and of its CI run is what a line's by and run take: one
// form each (activity.Forms), whoever checks it.
func TestASessionsClaimsAreALinesForms(t *testing.T) {
	t.Parallel()
	for _, by := range []string{"ci@example.com", "two words", strings.Repeat("a", 256), strings.Repeat("a", 257), "line\nbreak", "a‮b", "a\xffb"} {
		if claimedBy(by) != activity.Fits("by", by) {
			t.Errorf("by %q: a session's claim %v, a line's form %v", by, claimedBy(by), activity.Fits("by", by))
		}
	}
	for _, run := range []string{"https://ci.example.com/runs/1", "http://ci.example.com/runs/1", "https://ci.example.com/a b",
		"https://ci.example.com/" + strings.Repeat("a", 300), "https://ci.example.com/‮", "https://ci.example.com/\xff"} {
		if claimedRun(run) != activity.Fits("run", run) {
			t.Errorf("run %q: a session's claim %v, a line's form %v", run, claimedRun(run), activity.Fits("run", run))
		}
	}
}

// A line a server script asks for (an operation's start, notes and end, through act_start,
// act_note and act_end) waits for the door in silence: the script's call of the writer sends its
// stderr to /dev/null with no token (activityWrite), so a gone session's full buffers never hold
// it, and whatever the writer says of its wait reaches no session. Its wait is bounded by the
// writer's ask itself (cmd/devopsy's doorAsked, TestAnAskEndsWithinItsBound), about 7 seconds;
// the lines devopsy writes itself announce theirs.
func TestAScriptsClaimWaitsInSilence(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("no flock: the record's lock")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	const notice = "devopsy: waiting for the server's activity log, up to 7 seconds"
	// The server's devopsy: its writer says its wait on its stderr, as a project user's
	// devopsy's says it past its quiet time.
	fake := "#!/bin/sh\ncase \"$1\" in\n" + ActivityWriteFlag + ") echo " + Quote(notice) + " >&2 ;;\nesac\nexit 0\n"
	if err := testfile.Write(filepath.Join(bin, "devopsy"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, calls := range map[string]string{
		"start": "act_start --release 20261201120000\n",
		"note":  "act_note " + activity.KindSwitch + " --release 20261201120000\n",
		"end":   "act_started=1\nact_result " + activity.ResultOK + "\nact_end 0\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			base := filepath.Join(dir, name)
			if err := os.Mkdir(base, 0o755); err != nil {
				t.Fatal(err)
			}
			script := "set -eu\nbase=" + Quote(base) + "\n" + activityHelpers(activity.KindRelease, "shop/prod") + calls
			cmd := exec.Command("sh", "-c", script)
			cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
			var said bytes.Buffer
			cmd.Stderr = &said
			if err := cmd.Run(); err != nil {
				t.Fatalf("the script: %v\n%s", err, said.String())
			}
			if said.Len() != 0 {
				t.Errorf("a script's %s whose door waits said in its session: %q", name, said.String())
			}
		})
	}
}
