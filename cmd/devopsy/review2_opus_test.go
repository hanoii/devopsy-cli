package main

import (
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/images"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// The server's devopsy refusing a release by the image rule (img check, a data version lower
// than its data's) proves its lines like every other line it says in the session: the refusal,
// its details and its fixes are devopsy's own in the session's log ('=' after the time), as the
// lines around them are, and at a terminal they show under devopsy@one:.
//
// Review round 2, a bug: --images says through images.Set, whose Out is os.Stderr there
// (runImages, and --check-images alike) and whose sayAll writes report.Lines straight to Out,
// so neither goes through errOut, the session's one writer that proves: the server's own
// refusal, with the token in hand, arrives unproven, shown under @one: as any step's output,
// logged as another program's line (dropped past the log's cap), and never ErrorSeen.
func TestImageRuleRefusalArrivesProven(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd([]string{"FAKE_DB_VERSION=12"})
	write(t, filepath.Join(s.root, "shop", "prod", images.HistoryFile), "1\tdb\tran\tshop-prod-db\tsha256:b\t\t12\t\n", 0o644)
	first := s.current("prod")
	out, code := s.run([]string{"FAKE_DB_VERSION=11"}, "@prod", "--release")
	if code == 0 || s.current("prod") != first || !strings.Contains(out, "devopsy.data.version=11 is lower than its data's version, 12") {
		t.Fatalf("a release below its data's version not refused (%d):\n%s", code, out)
	}
	// The refused release keeps its log beside it.
	logs, _ := filepath.Glob(filepath.Join(s.root, "shop", "prod", "releases", "*", remote.LogFile))
	var log string
	for _, l := range logs {
		if !strings.HasPrefix(l, filepath.Join(s.root, "shop", "prod", first)+"/") {
			log = readString(l)
		}
	}
	at := regexp.MustCompile(`(?m)^[0-9-]{10} [0-9:]{8}([ =])(devopsy: .*)$`)
	saw := 0
	for _, m := range at.FindAllStringSubmatch(log, -1) {
		if !strings.Contains(m[2], "would run its data on an image its version does not allow") && !strings.Contains(m[2], "is lower than its data's version") {
			continue
		}
		saw++
		if m[1] != "=" {
			t.Errorf("the server's devopsy's line %q logged as another program's", m[2])
		}
	}
	if saw != 2 {
		t.Errorf("the refusal's lines not in the release's log (%d):\n%s", saw, log)
	}
}
