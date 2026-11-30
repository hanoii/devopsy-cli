package remote

import (
	"errors"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
)

// Review round 4 (opus4t), a bug: the server's judge of the images' own labels refusing for now
// (--check-start images exiting CheckStartAgain, 3) fails the fetch with that code, which
// not_live passes on, so the release exits 3 to the operator: docs/local.md gives 3 to a report
// that found something, and CheckStartAgain is a code read between devopsy's own pieces only.
// The judge of the file before the fetch, refusing for now the same way, exits 1 (not_live 1).
func TestReviewOpus4tImagesJudgeForNowIsNoOperatorCode(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	fake := `#!/bin/sh
if [ "$1" = --release-settings ]; then printf 'root=%s\nimages=%s\nkeep=5\nmax_keep=5\n' "$FAKE_ROOT" "$FAKE_ROOT"; exit; fi
id=$(pwd -P); id=${id%/code}; id=${id##*/}
mkdir -p "$FAKE_ROOT/images"
case "$*" in
  "-- config --format json"|"-- --profile * config --format json") printf '%s' '` + cfgJSON("app-prod-app", "mariadb:11", "x@sha256:abc") + `' ;;
  "-- --profile * pull --ignore-buildable" | "-- pull")
    echo "$id" > "$FAKE_ROOT/images/mariadb:11"; echo x > "$FAKE_ROOT/images/x@sha256:abc" ;;
  "-- build --pull")
    ` + fakeFetchTag + `echo "$id" >"$FAKE_ROOT/images/${t:-app-prod-app}" ;;
  --check-start*)
    [ "$*" != "--check-start images" ] || exit ${FAIL_START_IMAGES:-0}
    exit ${FAIL_START:-0} ;;
esac
exit 0
`
	write(t, filepath.Join(bin, "devopsy"), fake)
	fakeImageTools(t, bin)
	build := &Target{Name: "prod", Path: "app/prod", Mode: ModeBuild}
	root := t.TempDir()
	base := filepath.Join(root, build.Path)
	release := func(id string, extra ...string) (string, int) {
		t.Helper()
		write(t, filepath.Join(base, "releases", id, CodeDir, ".devopsy", "compose.yaml"), "services: {}\n")
		cmd := exec.Command("sh", "-c", ActivateScript(build, id, false, "app-prod", Phases{Run: []string{"deploy"}}, nil))
		cmd.Env = append([]string{"PATH=" + bin + ":/usr/bin:/bin", "FAKE_ROOT=" + root}, extra...)
		out, err := cmd.CombinedOutput()
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return string(out), ee.ExitCode()
		}
		if err != nil {
			t.Fatal(err)
		}
		return string(out), 0
	}
	if out, code := release("1"); code != 0 {
		t.Fatalf("a first release exits %d:\n%s", code, out)
	}
	againExit := strconv.Itoa(CheckStartAgain)
	_, file := release("2", "FAIL_START="+againExit)
	out, imgs := release("3", "FAIL_START_IMAGES="+againExit)
	if file != 1 || imgs != file {
		t.Errorf("the judge refusing for now: of the file the release exits %d, of the images %d (CheckStartAgain is %d), want both 1:\n%s", file, imgs, CheckStartAgain, out)
	}
}
