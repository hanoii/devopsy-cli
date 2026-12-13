package main

import (
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// A command a full restore offers goes through when run as offered.
//
// Bug (review of fix/restore-checks), failing until fixed: the way through
// a required import whose source is down is the variable set on the
// environment (docs/snapshots.md, the refusal's second fix), which lands
// in shared/.env. The restore that gets through that way then warns that
// the snapshot's shared/.env differs in that very variable and offers the
// same restore with --with-env. That restore reads its imports against the
// snapshot's shared/.env (activation.links points .devopsy/.env at it
// before the checks), where the variable is not set, so it is refused for
// the import again, whatever is set on the environment: the way through
// and the hint it brings undo each other, and a --with-env restore has no
// way through at the environment's level while the source is down.
func TestRestoreOfferedWithEnvGoesThroughAfterVarsSet(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, filepath.Join(s.dot, "compose.yaml"), "services:\n  app:\n    image: x\n    labels: [devopsy.import.BASE=proxy/BASE_DOMAIN]\n  db:\n    image: y\n", 0o644)
	fakeRunningProxy(s, "BASE_DOMAIN=vm1.example.com")
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}

	// The source exports it no longer, and the variable is set on the
	// environment, as the refusal and the docs say: the restore goes through.
	fakeRunningProxy(s)
	if out, code = s.run([]string{"BASE=mine.example.com"}, "@prod", "--vars", "set", "BASE"); code != 0 {
		t.Fatalf("--vars set (%d):\n%s", code, out)
	}
	out, code = s.run(nil, "@prod", "--snapshots", "restore", m[1], "--yes")
	if code != 0 {
		t.Fatalf("a restore with the variable set while its source is down (%d):\n%s", code, out)
	}

	// Every restore it offers, as offered (--yes for the question no
	// terminal answers here).
	for _, offered := range regexp.MustCompile(`(?m)^devopsy: \| \$ devopsy (@\S+ --snapshots restore .*)$`).FindAllStringSubmatch(out, -1) {
		args := append(strings.Fields(offered[1]), "--yes")
		before := s.current("prod")
		if again, code := s.run(nil, args...); code != 0 || s.current("prod") == before {
			t.Errorf("the restore offered, devopsy %s (%d), current %s (was %s):\n%s\noffered by:\n%s", offered[1], code, s.current("prod"), before, again, out)
		}
	}
}
