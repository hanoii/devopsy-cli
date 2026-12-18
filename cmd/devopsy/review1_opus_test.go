package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
)

// crashOnStart makes db of shop's environment env exit right after it starts, once the file the
// returned path names exists, as a data service whose image crashes on start does: compose
// start succeeds, as Docker's does, and db is exited when looked at; an up that waits naming db
// fails, as compose's --wait does. Through the fake docker's file for that project, which it
// sources on every call.
func crashOnStart(s *syncSetup, env string) string {
	s.t.Helper()
	on := filepath.Join(s.t.TempDir(), "crash")
	write(s.t, s.log+".shop-"+env, `if [ -e '`+on+`' ]; then
  cr_stopped="$DOCKER_LOG.stopped.${COMPOSE_PROJECT_NAME:-}"
  case "$*" in
    *" start "*)
      cr_w= cr_db=
      for cr_a; do
        if [ -n "$cr_w" ]; then
          grep -vx "$cr_a" "$cr_stopped" >"$cr_stopped.new" 2>/dev/null; mv "$cr_stopped.new" "$cr_stopped"
          [ "$cr_a" != db ] || cr_db=1
        fi
        [ "$cr_a" != start ] || cr_w=1
      done
      [ -z "$cr_db" ] || echo db >>"$cr_stopped"
      exit 0 ;;
    *" up -d --wait "*" db"*|*" up -d --no-deps --wait "*" db"*) exit 1 ;;
    *" up -d") : >"$cr_stopped"; rm -f "$DOCKER_LOG.down.${COMPOSE_PROJECT_NAME:-}"; echo db >>"$cr_stopped"; exit 0 ;;
  esac
fi
`, 0o644)
	return on
}

// Review round 1 (Opus), a bug: a service that exits right after its start (its image crashes
// on the data) is no service started. The sync's finish counts it left down (restoreServices'
// waitHealthy fails), and the sync goes on to its run step (sync_left); the record's one step
// after it (--sync-services start-left, startRecorded) then starts it once more, the start
// succeeds, the wait fails, and startLeftDown only warns of that: the service is dropped from
// the record and the sync ends ok, exit 0, a release that syncs goes live ok, with db down and
// nothing left to name it (--status, the next settle). Before the branch a release that syncs
// rolled back here, and a sync ended live-services-down. Each should end live-services-down
// naming db, exit 1, db kept in the record.
func TestReview1OpusStartLeftCountsACrashAsStarted(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, kind string
		args       []string
	}{
		{"a sync", activity.KindSync, []string{"--sync", "--yes"}},
		{"a release that syncs", activity.KindRelease, []string{"--release-sync", "--yes"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s, host := activitySetup(t)
			s.releaseProd(nil)
			if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
				t.Fatalf("dev (%d):\n%s", code, out)
			}
			on := crashOnStart(s, "dev")
			write(t, on, "", 0o644)
			from := len(activityLines(t, host))
			out, code := s.run(nil, append([]string{"@dev"}, c.args...)...)
			ls := activityLines(t, host)[from:]
			if !slices.Contains(fakeDown(s, "shop-dev"), "db") {
				t.Fatalf("db runs: the crash is not staged (%d)\n%s", code, out)
			}
			end := syncEnd(ls, c.kind, "shop/dev")
			rec := readString(filepath.Join(s.root, "shop", "dev", syncState))
			if end == nil || code != 1 || end.Result != activity.ResultLiveServicesDown || !slices.Contains(end.Down, "db") || !strings.Contains(rec, "stop db ") {
				t.Errorf("%s whose db crashes on start (%d): its end %+v, the record %q, want live-services-down naming db, exit 1, db kept in the record\n%s", c.name, code, end, rec, out)
			}
			if err := os.Remove(on); err != nil {
				t.Fatal(err)
			}
		})
	}
}
