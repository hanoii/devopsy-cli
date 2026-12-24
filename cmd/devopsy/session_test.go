package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// saidCommand prints what a session carries for a server's hints, as the server's
// processes see it.
const saidCommand = "#!/bin/sh\nprintf 'command=%s|address=%s|hint=%s\\n' \"${DEVOPSY_INTERNAL_COMMAND-unset}\" \"${DEVOPSY_INTERNAL_ADDRESS-unset}\" \"${DEVOPSY_INTERNAL_HINT_ADDRESS-unset}\"\n"

// sessionScripts are the scripts of the sessions FAKE_SSH_SCRIPTS logged in file, unquoted
// from the sh -c word ssh got.
func sessionScripts(t *testing.T, file string) []string {
	t.Helper()
	var scripts []string
	for _, s := range strings.Split(readString(file), "----\n") {
		s = strings.TrimSuffix(s, "\n")
		if q, ok := strings.CutPrefix(s, "sh -c '"); ok && strings.HasSuffix(q, "'") {
			scripts = append(scripts, strings.ReplaceAll(strings.TrimSuffix(q, "'"), `'\''`, "'"))
		}
	}
	return scripts
}

// Every session carries the operator's command as typed, its words as a shell reads them
// back (spaces, quotes, a newline, a leading dash, an empty word, an IPv6 server in
// brackets), and the address of the environment that session is on, as typed and as a
// release's hint names it (an alias without source: its resolved address): in a sync, the
// holder's the child's and the push's the parent's, both the one command. A devopsy a
// project command runs on the operator's machine opens its sessions with its own command,
// never its caller's.
func TestSessionsCarryTheCommandAndTheirAddress(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, filepath.Join(s.dot, "commands", "said"), saidCommand, 0o755)
	write(t, filepath.Join(s.dot, "commands", "outer"), "#!/bin/sh\n## Run: local\nexec devopsy @prod said inner\n", 0o755)
	home := ""
	for _, kv := range s.env {
		if v, ok := strings.CutPrefix(kv, "DEVOPSY_HOME="); ok {
			home = v
		}
	}
	write(t, filepath.Join(home, "config.yaml"), "releases:\n  root: "+s.root+"\naliases:\n  box: {to: \"devopsy@one:prod\", project: shop}\n", 0o644)
	s.releaseProd(nil)

	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"@devopsy@[::1]:prod", "said", "a b", "it's", "-n", ""},
			"command=devopsy '@devopsy@[::1]:prod' said 'a b' 'it'\\''s' -n ''|address=devopsy@[::1]:prod|hint=devopsy@[::1]:prod\n"},
		// An argument of several lines: no command carried, which a hint would offer cut.
		{[]string{"@box", "said", "x\ny"}, "command=unset|address=box|hint=devopsy@one:prod\n"},
		{[]string{"@box", "said"}, "command=devopsy @box said|address=box|hint=devopsy@one:prod\n"},
		{[]string{"outer"}, "command=devopsy @prod said inner|address=prod|hint=prod\n"},
	} {
		if out, code := s.run(nil, c.args...); code != 0 || !strings.Contains(out, c.want) {
			t.Errorf("%q (%d), want %q:\n%s", c.args, code, c.want, out)
		}
	}

	scripts := filepath.Join(s.root, "..", "scripts")
	if out, code := s.run([]string{"FAKE_SSH_SCRIPTS=" + scripts}, "@dev", "--release"); code != 0 {
		t.Fatalf("dev's first release, which syncs (%d):\n%s", code, out)
	}
	sessions := sessionScripts(t, scripts)
	holder, push := 0, 0
	for _, sc := range sessions {
		if !strings.Contains(sc, remote.CommandEnv+"='devopsy @dev --release'; export "+remote.CommandEnv+"\n") {
			t.Errorf("a session without the command:\n%s", sc)
		}
		want := "dev"
		switch {
		case strings.Contains(sc, "--sync-push"):
			push++
			want = "devopsy@one:prod"
		case strings.Contains(sc, "ready for sync in"):
			holder++
		default:
			continue
		}
		if !strings.Contains(sc, remote.AddressEnv+"='"+want+"' "+remote.HintAddressEnv+"='"+want+"' "+remote.EnvironmentEnv+"='shop-"+want[strings.LastIndex(want, ":")+1:]+"'; export ") {
			t.Errorf("a sync's session not on %s's address:\n%s", want, sc)
		}
	}
	if holder != 1 || push != 1 {
		t.Errorf("%d holders and %d pushes among %d sessions", holder, push, len(sessions))
	}
}

// The push's sessions to the child (the same server's --sync-exec, another's sync key) run
// the child's devopsy with the child's address for its hints, the one the push has for it (as
// typed on the same server, its key's on another), never the push's own session's, which is
// the parent's; the operator's command goes on to
// both, to another server's in the request, sshd's environment bringing none.
func TestSyncHopsNameTheChild(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	said := filepath.Join(t.TempDir(), "said")
	caps := filepath.Join(s.dot, "capabilities", "data")
	write(t, filepath.Join(caps, "export"), "#!/bin/sh\necho \"dump of $1\"\n", 0o755)
	write(t, filepath.Join(caps, "import"), "#!/bin/sh\ncat >/dev/null\nprintf '%s|%s|%s\\n' \"${DEVOPSY_INTERNAL_ADDRESS-unset}\" \"${DEVOPSY_INTERNAL_HINT_ADDRESS-unset}\" \"${DEVOPSY_INTERNAL_COMMAND-unset}\" >>"+said+"\n", 0o755)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	s.labels("FAKE_DB=stream")
	for _, c := range []struct {
		env  []string
		args []string
		want string
	}{
		{nil, []string{"@dev", "--sync", "--yes"}, "dev|dev|devopsy @dev --sync --yes\n"},
		{[]string{"DEVOPSY_SERVER_PROD=devopsy@one"}, []string{"@devopsy@two:dev", "--sync", "--yes"}, "devopsy@two:dev|devopsy@two:dev|devopsy @devopsy@two:dev --sync --yes\n"},
	} {
		write(t, said, "", 0o644)
		if out, code := s.run(c.env, c.args...); code != 0 || readString(said) != c.want {
			t.Errorf("%v (%d): the child's import saw %q, want %q:\n%s", c.args, code, readString(said), c.want, out)
		}
	}
}

// What a devopsy on a server says names what the operator typed, from the session, whether a
// flag runs it there or a project command does: a hint of another command on the environment
// names the address as typed (an alias without source:, never the release's resolved
// DEVOPSY_TARGET), one to sync its hint's form (an alias with source:), and one to run it
// again the operator's command itself, the project command's included. A command a project
// offers through --say with no address gets it the same way, its words around the command as
// written, unless it names one, is not devopsy's or takes none; with no session, it gets the
// release's. A shell's session carries the address and no command: what runs in it is the
// operator's typing.
func TestServerHintsNameWhatTheOperatorTyped(t *testing.T) {
	t.Parallel()
	s := newImportSetup(t)
	home := ""
	for _, kv := range s.syncSetup.env {
		if v, ok := strings.CutPrefix(kv, "DEVOPSY_HOME="); ok {
			home = v
		}
	}
	write(t, filepath.Join(home, "config.yaml"), "releases:\n  root: "+s.root+"\naliases:\n  box: {to: \"devopsy@one:prod\", project: shop}\n  live: {to: \"devopsy@one:prod\", source: "+s.project+"}\n", 0o644)
	// A project command in the release, which runs devopsy there.
	write(t, filepath.Join(s.base, "current", ".devopsy", "commands", "fix"), "#!/bin/sh\nexec devopsy --import db --resolved --yes\n", 0o755)
	write(t, filepath.Join(s.base, "current", ".devopsy", "commands", "said"), saidCommand, 0o755)

	if _, out, code := s.runIO(append(s.env, "FAKE_FAIL_IMPORT=1"), []byte("rows\n"), "@box", "--import", "db", "--yes"); code == 0 || !s.mark().IsImport() ||
		!strings.Contains(out, "to see the ways out:\ndevopsy: | $ devopsy @box --status\n") {
		t.Fatalf("a failing import's way out by the address typed (%d):\n%s", code, out)
	}
	for _, args := range [][]string{{"@box", "--import", "db", "--resolved", "--yes"}, {"@box", "fix"}} {
		want := "run it again:\ndevopsy: | $ " + remote.CommandOf(args) + "\n"
		if _, out, code := s.runIO([]string{"FAIL_START=shop-prod"}, nil, args...); code == 0 || !strings.Contains(out, want) {
			t.Errorf("%v (%d), want %q:\n%s", args, code, want, out)
		}
	}
	write(t, filepath.Join(s.base, remote.SyncIncompleteFile), remote.IncompleteLine("2026-10-22 10:00:00", "vm1:live", remote.IncompleteCopy, "the copy was cut", ""), 0o644)
	if _, out, code := s.runIO(nil, nil, "@live", "fix"); code == 0 || !strings.Contains(out, "sync it:\ndevopsy: | $ devopsy @live --sync\n") {
		t.Errorf("a sync's mark, by the hint's form of the address typed (%d):\n%s", code, out)
	}
	current := filepath.Join(s.base, "current")
	write(t, filepath.Join(current, ".devopsy", "commands", "here"), "#!/bin/sh\n## Run: local\n", 0o755)
	write(t, filepath.Join(current, ".devopsy", "commands", "offers"), `#!/bin/sh
devopsy --say warning "devopsy gc is due" "devopsy gc frees it" --fix "devopsy gc, or:" "devopsy gc" "devopsy @vm2:prod gc" "docker ps" \
  "devopsy here" "devopsy --version" "devopsy --gc" "devopsy --release" "devopsy --snapshots" "devopsy --snapshots restore 1"
`, 0o755)
	offered := func(typed, hint string) string {
		return "warning: devopsy gc is due\ndevopsy: | devopsy gc frees it\ndevopsy: | to fix it:\ndevopsy: | devopsy gc, or:\n" +
			"devopsy: | $ devopsy @" + typed + " gc\ndevopsy: | $ devopsy @vm2:prod gc\ndevopsy: | $ docker ps\n" +
			"devopsy: | $ devopsy here\ndevopsy: | $ devopsy --version\ndevopsy: | $ devopsy @" + typed + " --gc\n" +
			"devopsy: | $ devopsy @" + hint + " --release\ndevopsy: | $ devopsy @" + typed + " --snapshots\ndevopsy: | $ devopsy @" + hint + " --snapshots restore 1\n"
	}
	// A project's --say says its lines unproven: the check on such lines off.
	if _, out, code := s.runIO([]string{remote.ProofForgedEnv + "=1"}, nil, "@box", "offers"); code != 0 || !strings.Contains(out, offered("box", "devopsy@one:prod")) {
		t.Errorf("a project's commands by the address typed (%d):\n%s", code, out)
	}
	if out, code := runDevopsy(t, current, nil, "offers"); code != 0 || !strings.Contains(out, offered("devopsy@one:prod", "devopsy@one:prod")) {
		t.Errorf("a project's commands with no session (%d):\n%s", code, out)
	}
	typed := strings.TrimPrefix(saidCommand, "#!/bin/sh\n")
	if out, errs, code := s.runIO([]string{"SHELL=/bin/sh"}, []byte(typed), "@box", "--shell-host"); code != 0 || !strings.Contains(string(out), "command=unset|address=box|hint=devopsy@one:prod\n") {
		t.Errorf("a shell (%d):\n%s%s", code, out, errs)
	}
}

// A devopsy typed in a host shell names, in its hints, the environment of the release it
// runs in, never the one the shell was opened on: the operator moves in a shell, and a
// command copied from a hint must act on the environment that said it.
func TestShellHintsNameTheReleaseTheyRunIn(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	dev := filepath.Join(s.root, "shop", "dev")
	write(t, filepath.Join(dev, remote.SyncIncompleteFile), remote.IncompleteLine("2026-10-22 10:00:00", "devopsy@one:prod", remote.IncompleteCopy, "the copy was cut", ""), 0o644)

	cmd := exec.Command(binary, "@prod", "--shell-host")
	cmd.Dir = s.project
	// A devopsy typed in a shell says its lines unproven, as the shell's: the check on such
	// lines off (remote.ProofForgedEnv).
	cmd.Env = append(append([]string{}, s.env...), "SHELL=/bin/sh", remote.ProofForgedEnv+"=1")
	s.forged.Store(true)
	cmd.Stdin = strings.NewReader("cd " + remote.Quote(filepath.Join(dev, "current")) + " && " + remote.Quote(binary) + " --import db --resolved --yes\n" +
		remote.Quote(binary) + " --say info blocked --hint 'unblock it:' 'devopsy domains unblock'\n")
	out, _ := cmd.CombinedOutput()
	for _, want := range []string{"sync it:\ndevopsy: | $ devopsy @devopsy@one:dev --sync\n", "unblock it:\ndevopsy: | $ devopsy @devopsy@one:dev domains unblock\n"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("in dev's release, from a shell opened on prod, want %q:\n%s", want, out)
		}
	}
}

// A command offered to run again copies whole: every line of it after a "$ ", or the way
// out in words.
func TestRunItAgainIsNeverACutCommand(t *testing.T) {
	t.Parallel()
	s := newImportSetup(t)
	write(t, filepath.Join(s.base, "current", ".devopsy", "commands", "fix"), "#!/bin/sh\nexec devopsy --import db --resolved --yes\n", 0o755)
	if _, out, code := s.runIO(append(s.env, "FAKE_FAIL_IMPORT=1"), []byte("rows\n"), "@prod", "--import", "db", "--yes"); code == 0 || !s.mark().IsImport() {
		t.Fatalf("a failing import (%d):\n%s", code, out)
	}
	_, out, code := s.runIO([]string{"FAIL_START=shop-prod"}, nil, "@prod", "fix", "one\ntwo")
	if code == 0 || !strings.Contains(out, "run it again") {
		t.Fatalf("a resolve that fails to start (%d):\n%s", code, out)
	}
	if cut := "devopsy: | $ devopsy @prod fix 'one\ndevopsy: | two'\n"; strings.Contains(out, cut) {
		t.Errorf("the command to run again is cut over two lines:\n%s", out)
	}
}

// The operator's own command offered to run again is offered as typed, its text naming no
// placeholder (remote.Session.Again): every word of it is the operator's, a word in braces
// ('{service}') included, and none stands for a value to replace.
func TestRunItAgainNamesNoPlaceholderInTheOperatorsWords(t *testing.T) {
	t.Parallel()
	s := newImportSetup(t)
	write(t, filepath.Join(s.base, "current", ".devopsy", "commands", "fix"), "#!/bin/sh\nexec devopsy --import db --resolved --yes\n", 0o755)
	if _, out, code := s.runIO(append(s.env, "FAKE_FAIL_IMPORT=1"), []byte("rows\n"), "@prod", "--import", "db", "--yes"); code == 0 || !s.mark().IsImport() {
		t.Fatalf("a failing import (%d):\n%s", code, out)
	}
	_, out, code := s.runIO([]string{"FAIL_START=shop-prod"}, nil, "@prod", "fix", "{service}")
	if want := "devopsy: | fix what does not start, then run it again:\ndevopsy: | $ devopsy @prod fix '{service}'\n"; code == 0 || !strings.Contains(out, want) {
		t.Errorf("a resolve that fails to start (%d), want %q:\n%s", code, want, out)
	}
}

// Every gated session (its script prints remote.LockedMarker, then reads the operator's
// answer through --stdin-guard) carries the heartbeat's line, so the guard counts in the
// session's beat: one place makes it, where the gate is made (remote.Call with
// Gate). At the real beat the bound is the same two minutes either way.
func TestGatedSessionsCarryTheHeartbeatLine(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	s.releaseProd(nil)
	ids, err := os.ReadDir(filepath.Join(s.root, "shop", "prod", "releases"))
	if err != nil || len(ids) < 2 {
		t.Fatalf("prod's releases: %v, %v", ids, err)
	}
	names := []string{}
	for _, e := range ids {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	tmp := filepath.Dir(s.root)
	gated := 0
	for _, c := range []struct {
		what  string
		env   []string
		stdin []byte
		args  []string
	}{
		{"a release's upload", nil, nil, []string{"@prod", "--release"}},
		{"the write of what a child inherits", nil, nil, []string{"@dev", "--release"}},
		{"--import", nil, tarOf(t, map[string]string{"storage/file.txt": "imported\n"}), []string{"@prod", "--import", "app", "--yes"}},
		{"--vars set", []string{"SITE_NAME=shop"}, nil, []string{"@prod", "--vars", "set", "SITE_NAME"}},
		{"--vars unset", nil, nil, []string{"@prod", "--vars", "unset", "SITE_NAME"}},
		{"--releases remove", nil, nil, []string{"@prod", "--releases", "remove", names[0], "--yes"}},
		{"--snapshots import", nil, []byte("not a tar"), []string{"@prod", "--snapshots", "import"}},
		{"--destroy", nil, nil, []string{"@prod", "--destroy", "--yes"}},
	} {
		scripts := filepath.Join(tmp, "scripts."+strings.ReplaceAll(strings.Trim(c.what, "-"), " ", "-"))
		_, errs, _ := s.runIO(append([]string{"FAKE_SSH_SCRIPTS=" + scripts}, c.env...), c.stdin, c.args...)
		found := false
		for _, sc := range sessionScripts(t, scripts) {
			// The script prints the marker itself: a gated session's.
			if !strings.Contains(sc, `"`+remote.LockedMarker+`"`) {
				continue
			}
			found = true
			gated++
			if !strings.Contains(sc, "export "+remote.HeartbeatEnv+"=") {
				t.Errorf("%s: its gated session carries no heartbeat line, so its guard keeps two minutes whatever the beat", c.what)
			}
		}
		if !found {
			t.Errorf("%s opened no gated session:\n%s", c.what, errs)
		}
	}
	if gated < 8 {
		t.Errorf("%d gated sessions seen, want one a command at least", gated)
	}
}

// Past its gate (the script holds its locks and took the operator's go), an interrupt of a
// gated session says "interrupted" with what its caller says it may have left, exit 130, never
// that nothing was removed: a --destroy cut in its destroy step is under way on the server
// (gatedSession, remote.Call's GateOpened).
func TestDestroyInterruptedPastItsGateNeverSaysNothingRemoved(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	config := filepath.Join(s.dot, "config.yaml")
	write(t, config, strings.Replace(readString(config), "  release: deploy\n", "  release: deploy\n  destroy: teardown\n", 1), 0o644)
	// The destroy step says where it is (its pid), then waits while hold is there.
	tmp := t.TempDir()
	in, hold := filepath.Join(tmp, "in"), filepath.Join(tmp, "hold")
	write(t, hold, "", 0o644)
	write(t, filepath.Join(s.dot, "commands", "teardown"), "#!/bin/sh\n"+testfile.Waits+"echo $$ > \"$FAKE_IN_TEARDOWN.tmp\" && mv \"$FAKE_IN_TEARDOWN.tmp\" \"$FAKE_IN_TEARDOWN\"\nwaitGone \"$FAKE_HOLD_TEARDOWN\"\n", 0o755)
	s.releaseProd(nil)
	cmd := exec.Command(binary, "@prod", "--destroy", "--yes")
	cmd.Dir = s.project
	cmd.Env = append(append([]string{}, s.env...), "FAKE_IN_TEARDOWN="+in, "FAKE_HOLD_TEARDOWN="+hold)
	cmd.Stdin = strings.NewReader("")
	var errs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &errs, &errs
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.WaitDelay = time.Second
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// Whatever the cut session left running ends with its step, before the test's directories go.
	defer func() {
		pid, _ := strconv.Atoi(strings.TrimSpace(readString(in)))
		os.Remove(hold)
		for start := time.Now(); pid > 0 && syscall.Kill(pid, 0) == nil && time.Since(start) < startWait; time.Sleep(50 * time.Millisecond) {
		}
		time.Sleep(200 * time.Millisecond)
	}()
	for start := time.Now(); !fileExists(in); time.Sleep(50 * time.Millisecond) {
		if time.Since(start) > startWait {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Fatalf("the destroy never reached its step")
		}
	}
	_ = cmd.Process.Signal(syscall.SIGINT)
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		_ = cmd.Process.Kill()
		<-done
		t.Fatalf("devopsy did not end on Ctrl-C past its gate")
	}
	out := errs.String()
	if code := cmd.ProcessState.ExitCode(); code != 130 || !strings.Contains(out, "devopsy: error: interrupted\ndevopsy: | the destroy may have stopped halfway there\n") ||
		strings.Count(out, "interrupted") != 1 || !strings.Contains(out, "$ devopsy @prod --destroy\n") {
		t.Errorf("Ctrl-C in a destroy's step (exit %d, -1 is killed by the signal), want 130, \"interrupted\" once, what it may have left and the destroy again:\n%s", code, out)
	}
	if strings.Contains(out, "nothing removed") {
		t.Errorf("Ctrl-C in a destroy's step says nothing was removed, with the destroy under way:\n%s", out)
	}
}

// A gated session lost before its gate opened (ssh's 255, a host that refused the connection)
// says its caller's nothing, never what it may have left past the gate: its script got
// nothing and changed nothing (gatedSession, remote.Call's GateOpened).
func TestGatedSessionLostBeforeItsGateSaysNothingChanged(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	refused := filepath.Join(t.TempDir(), "ssh")
	write(t, refused, "#!/bin/sh\necho 'ssh: connect to host vm1 port 22: Connection refused' >&2\nexit 255\n", 0o755)
	out, code := s.run([]string{"DEVOPSY_SSH_COMMAND=" + refused, "EXTRA=x"}, "@prod", "--vars", "set", "EXTRA")
	if code != 255 || !strings.Contains(out, "nothing changed") {
		t.Errorf("--vars set to a host that refused the connection (%d), want 255 and nothing changed:\n%s", code, out)
	}
}

// --vars set failing in its script's shell, with no word of devopsy's there (shared/ it cannot
// write), says devopsy's error, its code kept: gatedSession says a failure itself
// (sessionFailed) for every caller. Skipped as root, which writes into a read-only directory.
func TestVarsSetFailingInItsShellSaysAnError(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only directory")
	}
	s := newSyncSetup(t)
	s.releaseProd(nil)
	shared := filepath.Join(s.root, "shop", "prod", "shared")
	if err := os.Chmod(shared, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(shared, 0o755) })
	out, code := s.run([]string{"EXTRA=x"}, "@prod", "--vars", "set", "EXTRA")
	if code == 0 {
		t.Fatalf("--vars set went through with shared/ read-only:\n%s", out)
	}
	if !strings.Contains(out, "devopsy: error: ") {
		t.Errorf("--vars set failing in its shell (%d) says no error of devopsy's:\n%s", code, out)
	}
}
