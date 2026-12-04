package main

import (
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// A frame of the server's log whose token the proofs lack shows its text, unproven, and --log
// shows no token (internals/logs.md), wherever the frame starts in its line: after a tool's
// unended row as at the line's start. Compose ends its progress with "\e[?25h" and no newline
// (internals/gotchas.md), so a line of devopsy's in the server's log often starts after it.
//
// Review round 3, a bug: serverLogLines takes a frame of an unknown token out only when the line
// is that frame alone (framedLog, anchored at the line's start); one after other bytes reaches the
// reader, which shows a whole token of digits after a frame's start as they came (stray), or,
// with no token in the proofs at all, the frame's start, end and token as plain bytes: a part
// whose token was not kept (decided: ProofsFile is appended to quietly when it cannot be
// written) shows its token in --log.
func TestJoinLogsShowsNoTokenInsideALine(t *testing.T) {
	t.Parallel()
	other := strings.Repeat("b", 32)
	session := "2026-10-17 10:00:00=devopsy release: release of @prod\n" +
		"2026-10-17 10:00:05=" + remote.LogAnchor + " a1\n" +
		"2026-10-17 10:00:06=devopsy: release exited 0\n"
	server := remote.LogSection + "2026-10-17 10:00:05 a1\n" +
		"\x1b[?25h\x1e" + other + ":devopsy: current is now 1\x1f" + other + "\n"
	for _, proofs := range []string{proofToken + "\n", ""} {
		got := joinedText(joinLogs(logRead(proofs, session, server)))
		if strings.Contains(got, other) || strings.ContainsAny(got, "\x1e\x1f") {
			t.Errorf("--log with the proofs %q shows a token:\n%q", proofs, got)
		}
		if !strings.Contains(got, "devopsy: current is now 1") {
			t.Errorf("--log with the proofs %q lost the line's text:\n%q", proofs, got)
		}
	}
}

// A quiet ask's refusal shows every word the door's stderr held: the lines the door proved as it
// said them, and any other words (sudo's own warning, a tool the door ran) inside the client's
// error, a refusal still. No warning and no error is ever hidden.
//
// Review round 3, a bug: heldRefusal keeps the other words in a doorWords under the report.Said of
// the proven lines, and every way a Said is said (sayDoorRefusal's PassOn, Logger.Words, whose
// Said.Error is its lines alone) passes the proven lines on and drops the error under them: once
// the door proved a line, the other words of its stderr show nowhere.
func TestMntReadyShowsTheDoorsOtherWords(t *testing.T) {
	t.Parallel()
	if reachesDocker() {
		t.Skip("this user reaches Docker, so --mnt-ready asks no door")
	}
	var said strings.Builder
	report.New(&said, false, 0).SayForAdmin(report.ErrorLevel, report.SpaceUnguarded)
	bin := t.TempDir()
	write(t, filepath.Join(bin, "said"), said.String(), 0o644)
	const warning = "sudo: unable to resolve host vm1: Name or service not known"
	write(t, filepath.Join(bin, "sudo"), "#!/bin/sh\necho '"+warning+"' >&2\n"+doorSays(filepath.Join(bin, "said"))+"exit 2\n", 0o755)
	dir := t.TempDir()
	out, code := runDevopsy(t, dir, []string{"PATH=" + bin + ":" + fakeBin(t) + ":/usr/bin:/bin", remote.ProofEnv + "=" + proofToken}, remote.MntReadyFlag, dir)
	if code != 1 || !strings.Contains(out, warning) {
		t.Errorf("the door's refusal through --mnt-ready (%d) lost sudo's warning:\n%s", code, out)
	}
}

// A release step is the project's: its words are the project's, as a project's command's are,
// so a step written as one of devopsy's hidden flags (--say) is refused before anything changes,
// a remote step's and a local one's alike: run, it would say its words proven as a line of the
// server's devopsy (internals/sessions.md: --say proves only with a token only a script of
// devopsy's own sets).
//
// Review round 3, a bug: a step's first word that starts with "-" passes every check
// (checkStepScopes), and the script runs the step as one of its own devopsy calls, the token in
// its environment (devopsyCall, the head's function, runInPlace's proofEnv), so --say takes it as
// its own (sayProof): the project's config says, proven, whatever line it likes, a remedy's
// command included. Decided: checkStepScopes refuses a step starting with a flag devopsy's help
// does not list (cli.StepFlagError).
func TestAStepsSayIsTheProjects(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, filepath.Join(s.dot, "config.yaml"), readString(filepath.Join(s.dot, "config.yaml"))+
		"  sayer: {release: {prepare: [\"--say warning said-by-the-project\"], run: deploy}}\n"+
		"  local-sayer: {release: {before: [{local: \"-v --say warning said-by-the-project\"}], run: deploy}}\n", 0o644)
	for _, env := range []string{"sayer", "local-sayer"} {
		out, code := s.run([]string{remote.ProofForgedEnv + "=1"}, "@"+env, "--release")
		if code != 1 || !regexp.MustCompile(`(?m)^devopsy: error: a (prepare|local) step --say: `).MatchString(out) || strings.Contains(out, "said-by-the-project\n") {
			t.Errorf("a release of %s whose step is --say (%d):\n%s", env, code, out)
		}
		if fileExists(filepath.Join(s.root, "shop", env)) {
			t.Errorf("a release of %s refused for its step left its directory on the server", env)
		}
	}
}
