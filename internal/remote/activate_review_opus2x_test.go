package remote

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/images"
)

// Review round 2 (opus2x), bug: not_live's fetch failure is now always an error ("its images'
// fetch failed"), so a release refused by img check (the data-version rule), which said its own
// error with its fixes, ends on a second error. The same holds for an interrupt ("the images'
// fetch was interrupted") and a --check-start images refusal. Before round 1's fix the outcome
// was an info line there.
func TestReviewOpus2xFetchRefusalSaysOneError(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	write(t, filepath.Join(bin, "devopsy"), `#!/bin/sh
if [ "$1" = --release-settings ]; then printf 'root=%s\nimages=%s\nkeep=5\nmax_keep=5\n' "$FAKE_ROOT" "$FAKE_ROOT"; exit; fi
mkdir -p "$FAKE_ROOT/images"
case "$*" in
  "-- config --format json"|"-- --profile * config --format json") printf '{"name":"app-prod","services":{"db":{"image":"%s","labels":{"devopsy.data":"true","devopsy.data.version":"%s"}}}}' "$DB" "${DB#*:}" ;;
  "-- --profile * pull --ignore-buildable") echo "$IMG" >"$FAKE_ROOT/images/$DB" ;;
esac
exit 0
`)
	fakeImageTools(t, bin)
	root := t.TempDir()
	tg := &Target{Name: "prod", Path: "app/prod", Mode: ModeBuild, Address: "vm1:prod", Project: &Project{Name: "app"}}
	base := filepath.Join(root, tg.Path)
	release := func(id string, env ...string) (string, error) {
		t.Helper()
		write(t, filepath.Join(base, "releases", id, CodeDir, ".devopsy", "compose.yaml"), "services: {}\n")
		cmd := exec.Command("sh", "-c", ActivateScript(tg, id, false, "app-prod", Phases{Run: []string{"deploy"}}, nil))
		cmd.Env = append([]string{"PATH=" + bin + ":/usr/bin:/bin", "FAKE_ROOT=" + root}, env...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	if out, err := release("1", "DB=mariadb:11.8", "IMG=I1"); err != nil {
		t.Fatalf("release 1 (%v):\n%s", err, out)
	}
	write(t, filepath.Join(base, images.HistoryFile), "1\tdb\tran\tmariadb:11.8\tI1\tmariadb@I1\t11.8\t11.8\n")
	out, err := release("2", "DB=mariadb:11.4", "IMG=I0")
	if err == nil || !strings.Contains(out, "is lower than its data's version") {
		t.Fatalf("release 2 not refused (%v):\n%s", err, out)
	}
	if n := strings.Count(out, "devopsy: error: "); n != 1 {
		t.Errorf("a release img check refused says %d errors, want 1:\n%s", n, out)
	}
}
