package activity

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Review round 4 (Mythos), security: the writer follows a link at the log's path. The setup
// takes no link there (activityRead refuses it as "no file of its own", and the root run
// refuses it again), but openRegular opens through it, so every line the server's devopsy
// writes lands in whatever file of the deploy user's the link names (here its config, which
// no longer parses once a JSON line is appended), and W0016 never shows, the lines counting
// as taken. Only someone who can put a name in the log's directory can make the link: no one
// but root on a server set up as devopsy wants it, but any owner or writer of a directory the
// setup refused (another user's /var/lib/devopsy, one others may write), where the setup says
// it touches nothing and the writer goes on writing. The reader follows it too, and prints
// the file's lines as the log's.
func TestAppendAndReadNeverFollowALink(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	victim := filepath.Join(dir, "config.yaml")
	const before = "releases:\n  keep: 5\n"
	if err := os.WriteFile(victim, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	logs := filepath.Join(dir, "devopsy")
	if err := os.Mkdir(logs, 0o755); err != nil {
		t.Fatal(err)
	}
	g := Log{Path: filepath.Join(logs, "activity.log"), Unwritten: filepath.Join(dir, "unwritten")}
	if err := os.Symlink(victim, g.Path); err != nil {
		t.Fatal(err)
	}
	g.Append(Line{Kind: KindServerSetup, Phase: PhaseEnd, Result: ResultOK})
	got, err := os.ReadFile(victim)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != before {
		t.Errorf("a line was written through a link at the log's path, into the file it names:\n%s", got)
	}
	if n := UnwrittenCount(g.Unwritten); n != 1 {
		t.Errorf("%d lines counted as not taken by a log that is a link, want 1", n)
	}
	// The reader takes no link either: no log of its own, an error.
	if r, err := ReadSince(g.Path, time.Time{}); err == nil {
		t.Errorf("a link at the log's path read as the log, %d lines of the file it names", len(r.Entries))
	}
}
