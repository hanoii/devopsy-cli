package main

import (
	"os"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/cli"
)

// Review round 4 (mythos4u), a bug: a word a flag does not take, or a value one lacks, is a
// usage error wherever it stands among the words. --from's address is loaded inside the loop
// over the words (typedTarget in runSync and runRemoteRelease), so one that names nothing
// configured ends the command with its 1 before the words after it are read: the same command
// line exits 2 with --bogus before --from and 1 with it after.
func TestWordsAfterFromAreStillUsage(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	for _, args := range [][]string{
		{"@dev", "--sync", "--bogus", "--from", "@nosuch"},
		{"@dev", "--sync", "--from", "@nosuch", "--bogus"},
		{"@dev", "--reset", "--from", "@nosuch", "--bogus"},
		{"@dev", "--release-sync", "--from", "@nosuch", "--bogus"},
		{"@dev", "--release", "--from", "@nosuch", "--accept-image"},
	} {
		os.Remove(s.sshLog)
		out, code := s.run(nil, args...)
		if code != cli.UsageCode {
			t.Errorf("%v: exit %d, want %d:\n%s", args, code, cli.UsageCode, out)
		}
		if fileExists(s.sshLog) {
			t.Errorf("%v opened a session before its usage error", args)
		}
	}
}

// Review round 4 (mythos4u), a bug: --debug environments <address> is the third place an
// address is typed, and the one left outside typedTarget. One that is none by its grammar, or
// that names nothing configured, prints "error:" on stdout (--yaml: a warning and {}) and exits
// 0, where the first argument and --from exit 2 and 1 for the same address.
func TestDebugEnvironmentsAddressTyped(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	for _, c := range []struct {
		args []string
		want int
	}{
		{[]string{"--debug", "environments", "@a/b/c"}, cli.UsageCode},
		{[]string{"--debug", "environments", "@"}, cli.UsageCode},
		{[]string{"--debug", "environments", "--yaml", "@a/b/c"}, cli.UsageCode},
		{[]string{"--debug", "environments", "nosuch"}, 1},
		{[]string{"--debug", "environments", "--yaml", "nosuch"}, 1},
	} {
		if out, code := s.run(nil, c.args...); code != c.want {
			t.Errorf("%v: exit %d, want %d:\n%s", c.args, code, c.want, out)
		}
	}
}
