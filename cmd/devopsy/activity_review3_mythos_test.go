package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Review round 3 (Mythos), bug: W0016's count is worded by setupItems with
// activityUnwrittenFile(), the path of the devopsy that words the server's facts, which for
// --server-info and --server-setup is the operator's: the line says the lines are "counted in"
// a file under the operator's own config directory, where there is none, never the server's,
// beside the deploy user's config (the facts' ConfigFile), where the count is. The other tests
// miss it since their operator and their server share one DEVOPSY_HOME; here the operator has
// its own, as on any real pair of machines.
func TestW0016NamesTheServersCountFile(t *testing.T) {
	t.Parallel()
	s, _ := setupServer(t)
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes", "--root", s.root); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	tmp := filepath.Dir(s.root)
	served, operator := filepath.Join(tmp, "home"), filepath.Join(tmp, "operator")
	write(t, filepath.Join(served, activityUnwritten), "xxx", 0o600)
	// The real fake under another name, and in front of it one that gives every session the
	// server's config directory, as a login there has its own: the operator's is another.
	bin := filepath.Join(tmp, "bin")
	replaceFake(t, filepath.Join(bin, "fakessh.real"), syncFakeSSH)
	s.fake("fakessh", "#!/bin/sh\n[ \"$1\" = -G ] || export DEVOPSY_HOME="+remote.Quote(served)+"\nexec \"$(dirname \"$0\")/fakessh.real\" \"$@\"\n")
	env := []string{"DEVOPSY_HOME=" + operator}
	// --server-setup with no --yes and no terminal shows the server's state, then fails to ask.
	for _, args := range [][]string{{"--server-info"}, {"--server-setup"}} {
		out, _ := s.run(env, append([]string{"@devopsy@one:"}, args...)...)
		if !strings.Contains(out, "W0016") || !strings.Contains(out, "3 of devopsy's lines were not taken") {
			t.Fatalf("%s: no W0016 of the server's count:\n%s", args[0], out)
		}
		// The path alone: --server-info's layout may put it on a row of its own.
		if !strings.Contains(out, filepath.Join(served, activityUnwritten)) {
			t.Errorf("%s: W0016 does not name the server's count, %s:\n%s", args[0], filepath.Join(served, activityUnwritten), out)
		}
		if strings.Contains(out, filepath.Join(operator, activityUnwritten)) {
			t.Errorf("%s: W0016 names a file on the operator, %s, which holds no count:\n%s", args[0], filepath.Join(operator, activityUnwritten), out)
		}
	}
}
